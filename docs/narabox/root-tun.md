# `narabox-root` Root TUN 守护进程说明

`narabox-root` 是本 fork 新增的一个**隐藏** cobra 子命令。核心实现抽离至共享包 `experimental/naraboxroot/`（全部带 `//go:build linux`，`GOOS=android` 会自动满足该 tag）：`run.go`（生命周期/锁/信号/FIFO 与参数解析）、`service.go`（gRPC handler 与回滚）、`dns_config.go`（纯配置解析）、`dns_hijack.go`（7 链 iptables/netlink 安装清理）、`sys.go`（看门狗、2 MiB 日志截断与文件归属）、`memory_android.go`/`memory_other.go`（Bionic 内存回收）以及 `cgo_export_android.go`（在 `libbox.so` 中导出 `narabox_run_root` C 入口）；`cmd/sing-box/cmd_narabox_root.go` 为薄 CLI 入口。在 Android 上由 5.8 KB 轻量 C 启动器（`libboxcore.so`）`dlopen` 同目录的 `libbox.so` 并调用 `narabox_run_root`，与 VPN 模式共享同一份 sing-box 核心。

它解决的问题是：在不启动 Android `VpnService` 的情况下，以 **root 权限直接创建 TUN 网卡并接管系统路由与 DNS**，从而让非 VPN 模式（或直接 Root 模式）也能跑完整 sing-box 核心。

## 1. 启动命令与参数

在 Android 上由 `clients/android/.../bg/RootDaemonController.kt` 通过 `su` 调用，形式如下：

```bash
libboxcore.so narabox-root \
  --config-file /data/user/0/io.narabox.android/files/runtime-root.json \
  --base-dir /data/user/0/io.narabox.android/files/root-tun \
  --working-dir /storage/emulated/0/Android/data/io.narabox.android/files \
  --temp-dir /data/user/0/io.narabox.android/cache \
  --uid <AppUID> \
  --gid <AppUID> \
  --pid-file /data/user/0/io.narabox.android/files/root-tun.pid
```

| 参数 | 必填 | 说明 |
| --- | --- | --- |
| `--config-file` | 是 | 编译后的 sing-box JSON 配置路径或启动期 FIFO 命名管道路径（也兼容 `-c`/`--config` 作为回退；FIFO 读取后立即 unlink 避免节点明文落盘）。启动后会先转成绝对路径再切换工作目录 |
| `--reload-fifo` | 否 | 热重载专用 FIFO 命名管道路径（Android Root TUN 默认启用，读取新配置载荷后自动清理） |
| `--fallback-config-file` | 否 | FIFO 不可用时的降级临时配置文件路径，读取后立即删除 |
| `--block-ipv6-data` | 否 | 当关闭 TUN IPv6 且开启“阻断非 DNS IPv6 流量”时传入，安装 `narabox-v6-blk` 拦截非 DNS IPv6 出站并保留 NDP/MLD 与链路本地 DHCPv6 |
| `--base-dir` | 是 | 控制面目录。`command.sock`、`root-tun.lock` 与残留清理用的 `root-tun-dns.rules` 放在这里（Android 传入 `files/root-tun`，与 libbox 的 `files/command.sock` 隔离） |
| `--working-dir` | 是 | 工作目录（进程会 `chdir` 到这里，Android 传 `getExternalFilesDir`）。缓存与 rule-set 文件存放处，正常退出/启动失败时递归 `chown` 回 `--uid`/`--gid`（**跳过符号链接**） |
| `--temp-dir` | 否 | 临时目录，默认取 `os.TempDir()`（Android 上由 Kotlin 传入 `cacheDir`），启动前转绝对路径 |
| `--uid` / `--gid` | 建议传 | App 的 UID/GID，用于 `chown command.sock`、文件归属，以及 **Android UID 看门狗**；只传其中一个也会用 `-1` 语义保留另一属主 |
| `--pid-file` | 否 | PID 文件路径（Android 传 `files/root-tun.pid`），启动前转绝对路径，正常退出时删除 |
| `--log-max-lines` | 否 | `StartedService` 环形日志缓冲行数，默认 `3000`（Android 未显式传） |
| `--oom-killer-enabled` / `--oom-killer-disabled` / `--oom-memory-limit` | 否 | 显式开启时透传用户 OOM 控压上限与策略（并设置 `debug.SetMemoryLimit`）；未传 `--oom-killer-enabled` 时默认以仅监控模式（`killerDisabled=true`、`limit=0`）启用上游可用内存压力感知，使 `sing-tun` 原生 Go 栈默认支持 `MemoryPressure` 动态缩容与负载回落后自动 `FreeOSMemory()`（绝不杀连接） |

## 2. 控制通道（command.sock）

守护进程在 `<base-dir>/command.sock` 监听 Unix Domain Socket：

- 单实例保护：在 `<base-dir>/root-tun.lock` 上以 `O_NOFOLLOW` 打开并校验普通文件后持有 `flock(LOCK_EX|LOCK_NB)` 独占锁（进程退出自动释放，锁文件本身保留）；启动创建 `baseDir` 后即经 `chownDirNoFollow`（不跟随符号链接）将目录归属同步给 `--uid/--gid`，避免开机脚本先建目录导致非 Root App 无法清理残留文件。第二个实例启动会直接以 `another narabox-root instance is already running` 失败退出，不会 unlink 已运行实例的 socket、覆盖 PID 文件或争抢同名 iptables 链；PID 文件同样以 `O_NOFOLLOW` 写入，符号链接会报错并记 Warn。
- 权限与发布：`StartOrReloadService` 启动并发 goroutine 之前，先在暂存路径 `<base-dir>/command.sock.tmp` 上以 `umask(0o117)` 原子创建 `0660` socket，校验 `Lstat` 为 `ModeSocket` 后用 `Lchown <uid>:<gid>`（`--uid`/`--gid` 任一传入即可，未传的一方保持原属主），避免在并发 I/O 期间修改全局 `umask` 剥离目录执行位，也避免跟随符号链接；待核心启动、DNS 劫持与 `grpcServer.Serve` 就绪并再次确认 `ctx.Err() == nil` 后再原子 `os.Rename` 发布为 `command.sock`（退出窗口到达时直接中止而不发布）。
- 协议：gRPC，注册了两个上游服务外加标准健康检查：
  - `daemon.StartedService`：查询状态、连接列表、日志流等（与 libbox 客户端同一套接口；不包含重载/停止方法）。
  - `daemon.ManagedService`：`ReloadService` / `StopService` 等托管服务接口。
  - `grpc_health_v1.Health`：`StartedService` 和 `ManagedService` 均报告 `SERVING`。
- 客户端连接约定：Android 侧 libbox 的命令客户端默认拨 `<basePath>/command.sock`（`basePath` 为 `filesDir`），与 root 专用的 `<filesDir>/root-tun/command.sock` 不同。Root TUN 运行期间由 `RootDaemonController` 调用 Go 侧新增的 `libbox.SetCommandSocketPath`（实现在 `experimental/libbox/command_socket_override.go`）把客户端拨号路径切到 root socket；退出/停止时传空字符串恢复默认。

**与 Android 客户端的握手方式**：Kotlin 侧 `start()` 轮询等待 `<root-tun>/command.sock` 可连接，并用 `/proc/<pid>/stat` 的 starttime 与状态位确认进程存活（非 zombie）；`resolveTargetDaemon()` 仅在清理残留时额外校验 `/proc/<pid>/cmdline` 含 `narabox-root`。若进程提前退出，会读取 `root-stderr.log` 尾部并抛错清理。

## 3. 重载、停止与回滚

支持四种生命周期触发方式：

| 方式 | 行为 |
| --- | --- |
| 信号 `SIGHUP` | 信号在 `runNaraboxRoot` 入口即注册（早于任何副作用）；就绪后由单重载 worker 通过容量 1 队列合并执行 `ServiceReload(ctx)`（不阻塞 SIGTERM/ServiceStop，突增 SIGHUP 最多合并为 1 在途 + 1 待执行；启动阶段收到 SIGHUP 仅告警忽略），从 `--config-file` 重新读取配置 |
| gRPC `ManagedService.ReloadService` | 重新读取 `configPath` 并应用；请求 `ctx` 贯穿启动与 DNS 劫持安装，取消/超时会在提交 `lastGoodConfig` 前触发回滚 |
| 信号 `SIGINT` / `SIGTERM` | 信号 goroutine 立即 cancel 上下文并置 `stopping`；若在启动期到达，执行完整 `failCleanup` 后优雅返回 `nil`（退出码 0）；运行期触发 `cleanup()` 先取消再等 `reloadMu` → 停 TUN/核心 → 清理 iptables（≤5s 预算）→ 优雅停 gRPC（超时 1 秒强停）→ 刷 DNS 缓存（≤2s）→ 删 socket/PID → `chown` 工作目录 |
| 信号 `SIGUSR1` / `SIGUSR2` | Android Doze 休眠/唤醒联动（原子状态合并并去重冗余信号，不丢弃最新信号也不因重复 `SIGUSR1` 触发多余 STW GC；启动期信号在就绪后补执行，且重载/回滚新实例自动延续 Doze 暂停态）：`SIGUSR1` 调用 `CloseIdleConnections()` + `PauseManager().DevicePause()` + `debug.FreeOSMemory()` 并使 UID 看门狗退避至 60s，`SIGUSR2` 调用 `PauseManager().DeviceWake()` 并立即唤醒看门狗恢复 10s 巡检 |
| gRPC `ServiceStop` / App 触发停止 | 置 `stopping`、cancel 上下文并关闭 `stopChan`（`sync.Once` 保护），触发与 SIGTERM 相同的 `cleanup()` 流程 |

**配置回滚机制（`applyConfigLocked`）**：

1. 每次 reload 由 `reloadMu` 串行化，停止中（`stopping.Load()`）直接拒绝，且 `ServiceReload` 服务端默认附加 `40s` 超时预算（防止无 deadline 的阻塞客户端无限挂起）；入口先检查 `ctx.Err()` 再拆除当前 DNS 劫持（若拆完规则后发现请求已取消且非停止态，则恢复 `lastGoodConfig` 的 DNS 劫持）；核心启动后、DNS 劫持后也会检查请求 `ctx`，取消/超时会先清理新规则再回滚（若此时守护进程已在停止态，则跳过重启旧配置直接清理返回 `os.ErrClosed`），避免“内存已生效、磁盘被调用方恢复”的分叉。
2. 应用新配置前先清理当前 DNS 劫持规则，调用 `StartOrReloadService` 启动/重载核心，再按新配置重建 DNS 劫持（`rootDnsHijack` 在尝试安装任一链之前即记录 `*Touched` 状态，并仅在清理未超时且无 xtables 锁错误（如 `exit status 4`）时置 `cleaned = true`、`initialCleanDone = true`，既避免 `setup()` 入口重复空跑第二轮 `iptables`/`ip6tables` 清理 fork，又防止安装中途失败或锁争用导致残留链与重复 `OUTPUT` 跳转）；若从启用劫持切换为关闭劫持，重载成功后同样刷新 Android DNS 缓存；初始安装/重载安装分别受 `iptablesSetupBudget = 8s` 总预算约束，IPv6 阶段超时/取消时会调用 `cleanup()` 一并撤销已安装的 IPv4 规则/路由。
3. 如果核心启动失败、DNS 劫持建立失败或被取消，`rollbackConfigLocked` 会先清理失败/取消配置可能留下的 DNS 劫持规则，再回滚到内存中的 `lastGoodConfig`（上一次确认可用的配置，初次启动成功后写入），并在处于 Doze 暂停态时为回滚实例重新应用暂停；没有 `lastGoodConfig` 可用或服务回滚失败时会先清理规则、再关闭服务并返回明确错误，不会谎报“已回滚”。
4. `reportReloadFailure` 区分两种回滚结果：**服务回滚失败**（`CloseService` 关停并报 `rollback failed`）与**服务已回滚但 DNS 劫持恢复失败**（服务保留运行、无劫持，返回 `service rolled back but dns hijack restore failed`，由日志/调用方告警）。**因此 `CloseService()` 不能用 `sync.Once` 包住**（它自身幂等，但一次失败的 rollback 关闭后 daemon 可能还要继续跑）。
5. 仅关闭核心服务发生在服务回滚失败/无 `lastGoodConfig` 时；DNS 劫持恢复失败不会擅自停掉网络，但会显式上报。
6. 启动失败路径（`failCleanup`）与正常退出一样会在 `--uid`/`--gid` 任一传入时对 `working-dir` 递归 `chown`（跳过符号链接），避免 root 新建的缓存文件留给非 root 的 VPN/NORMAL 模式；仅当已尝试过 DNS 劫持或检测到持久化残留文件（`root-tun-dns.rules` / `root-tun-dns.dirty`）时才调用 `cleanupDnsHijackIfNeeded()` 拉起清理（避免干净环境多余 fork，同时兜底清掉上次崩溃残留）。

**废弃配置项不会导致 fatal 退出**：`narabox-root` 启动时故意**不注册 `adapter.PlatformInterface`**，与 libbox/boxdd 对齐，让 `daemon` 的 deprecated collector 把废弃字段警告汇报给 UI，而不是像普通 CLI 那样通过 stderrManager 直接 `fatal` 退出。修改这块逻辑时不要把 `adapter.PlatformInterface` 加回去（否则 TUN 会走平台接口分支，而不是原生 Linux/Android `auto_route`/`auto_redirect`）。

## 4. DNS 劫持实现细节

sing-box 的 `dns_mode: hijack` 在普通 Linux 下由 tun 栈处理，但在 Android Root 模式下需要 `narabox-root` 自己补齐 iptables 规则（`rootDnsHijack`）。

- **触发条件**：解析 JSON 中第一个 `type == "tun"` 的 inbound，要求其 `auto_route` 或 `auto_redirect` 为真（或者显式指定了 `dns_mode`），且计算出的 `dns_mode` 为 `hijack`（`auto_route: true` 时 `dns_mode` 默认为 `hijack`）。不满足条件则不装 iptables 规则；存在多个 `dns_mode: hijack` 的 tun inbound 时只为第一个安装并打 Warn。
- **地址与标记对齐上游 sing-tun**：
  - TUN DNS 地址优先取 `dns_address`（严格过滤并 `.Unmap()`，与 sing-tun 行为一致），未指定时取 `address`（同步兼容已废弃的 `inet4_address`/`inet6_address`）对应网段的 `.Next()`（仅当该地址族有 TUN 前缀时）；策略路由规则优先级为 `max(iproute2_rule_index - 1, 1)`。当 `dns_address` 位于 TUN 网段之外时，优先分配一个非 Android 保留的独立 fwmark 位（如 `0x00200000`）并在 `mangle OUTPUT` 安装 `narabox-dns-mark` 链仅对命中 DNAT 条件的 53 端口流量打标，使 `rulePrio` 策略规则限定为 `fwmark <dnsMark>/<dnsMark> to <dns>/32 lookup <tableIndex>`（既彻底避免绕过 `sing-tun` 分应用/接口排除或误劫持外部 IP 的 443/非 DNS 流量，又在未设置 `default_mark` 时杜绝自回环）；仅当内核不支持 `mangle` 表时回退至 `rulePrio - 1` 的 `fwmark <mark>/<mark> to <dns> goto <target>` 豁免方案（若此时 `default_mark == 0` 或 `iproute2_rule_index <= 2` 则拒绝安装并回滚以防成环）。
  - `fwmark`：读取配置中的 `route.default_mark`（Android `RuntimeTunInjector` 在 `auto_redirect: false` 时默认注入 `0x04000000`）；未设置（`0`）或命中 Android 保留掩码 `0xE31FFFFF` 时启用 `--uid-owner 0 -j RETURN` 兜底防止自回环，否则严格遵循配置中的 `excludedUIDRanges`（对齐默认 `tunRootProcessPolicy = "include"`）。**切勿**在 Root TUN 的 `narabox-dns-*` 链中豁免 Android `protectedFromVpn` 位（`0x20000/0x20000`）：`narabox-root` 不运行于 `VpnService` 下，且 Android `netd` 会为所有系统 DNS 套接字打上 `0x0F0068`（含 `0x20000`），豁免该位会导致全部系统 DNS 绕过劫持与阻断。
  - 自动排除 `exclude_uid` / `exclude_uid_range`、自身 App UID，并镜像上游 `sing-tun/tun_rules.go` 纯算术展开 `include_android_user` 为补集 UID 排除区间；UID range 解析支持十进制与 `0x` 前缀，`start > end` 视为非法并拒绝该配置（比上游严格，避免 `ranges.Revert` 异常把全部 UID 纳入排除）。
- **iptables / ip6tables 链（共 10 链）**：
  - `narabox-dns-out`（IPv4 & IPv6 `nat OUTPUT`）：DNS 输出重定向链。`OUTPUT` 钩子仅匹配 `-p udp --dport 53` 与 `-p tcp --dport 53` 才跳入该链（非 DNS 连接彻底跳过链内 mark/CIDR/owner 检查），链首 `-o lo -j RETURN` 短路本机流量，owner UID 豁免经 `ranges.Merge` 合并为最少连续区间；与上游本地绕过语义对齐：RETURN `127.0.0.0/8`、`169.254.0.0/16`、`224.0.0.0/4`、`255.255.255.255`（IPv6 为 `::1/128`、`ff00::/8`，双栈 `dns4` 可用且 `narabox-dns-v6blk` 已接管链路本地阻断时在 NAT 侧放行 `fe80::/10` 交由 `filter OUTPUT` 立即 `REJECT`），且 DNAT 规则带 `! -o lo`，不劫持发往本机/局域网服务的 DNS。
  - `narabox-dns-mark`（IPv4 & IPv6 `mangle OUTPUT`）：外部 `dns_address` 专用打标链（默认 TUN 网段内 DNS 不安装，零额外 fork），与 `narabox-dns-out` 共享同样的端口 53 范围、mark/UID 豁免条件，仅对真正被劫持的 53 端口 DNS 包设置独立 fwmark 位。
  - `narabox-dns-v6blk`（IPv6 `filter OUTPUT`）：IPv6 DNS 阻断链。`OUTPUT` 钩子仅匹配 `udp/53` 与 `tcp/53`，链首 `-o lo -j RETURN` 并放行 `::1/128`、`ff00::/8` 与核心自身 `outputMark`/`resetMark`（**绝不豁免 `0x20000`**）。双栈 `auto_redirect`（`linkLocalOnly`）模式下仅对 `! -o lo -d fe80::/10` 执行 `REJECT`，避免路由器 RDNSS 链路本地 DNS 绕过并让 `netd` 毫秒级回退；无可用 IPv6 DNS（仅 IPv4 场景）时才对全部非 `lo` IPv6 端口 53 执行 `REJECT`。因 Linux `NF_INET_LOCAL_OUT` 不会在 `mangle OUTPUT` 重路由后刷新 `filter OUTPUT` 看到的出接口 `state->out`，本链**绝不**匹配 `-o <tunIface>` 或 `inputMark`/`tproxyMark`。仅当存在可用 IPv4 DNS（`dns4`）时才在 IPv6 NAT 失败后回退到全量 IPv6 阻断，避免 IPv6-only TUN 被断 DNS。
  - `narabox-dns-v6guard`（IPv6 `mangle POSTROUTING` 第 1 位）：重路由失败防护链，插入在高通 `qcom_qos_reset_POSTROUTING` 清标之前，钩子仅匹配 `udp/53` 与 `tcp/53`。此时 `state->out` 为真实的最终出接口：放行 `-o lo`、`-o <tunIface>` 与 `ff00::/8`，对仍携 `inputMark` 或 `tproxyMark` 却未能重路由进 TUN/`lo` 的包（例如 `SO_BINDTODEVICE` 绑定物理网卡的探测包）执行静默 `DROP`，零数据面误杀且同时覆盖双栈与纯 IPv6 `auto_redirect`。非 `auto_redirect` IPv6 NAT 场景下：外部 `dns6` 已经 `narabox-dns-mark` 打标时按 `--mark <dnsMark>/<dnsMark>` 精确 `DROP`；外部 `dns6` 但无 `dnsMark`（`default_mark` 占满全部 Android 可用 fwmark 位导致回退旧版 `fwmark goto` 豁免）时按 `-m conntrack --ctstate DNAT` 作用域化 `DROP`（排除应用与核心自身直连该外部解析器的查询从未被 DNAT，绝不被误杀）；TUN 网段内 `dns6` 才按 `-d <dns6>/128` 全量 `DROP`。
  - `narabox-dns-v4guard`（IPv4 `mangle POSTROUTING` 第 1 位）：IPv6 守卫的镜像链，覆盖 `sing-tun` `auto_redirect` 对 UDP/53 的 `DNAT --to-destination <dns4>` 与非 `auto_redirect` 的 `narabox-dns-out` DNAT。二者都依赖 `nat OUTPUT` 之后的 `ip_route_me_harder()` 重路由进 TUN，而绑定物理网卡的套接字（`SO_BINDTODEVICE`）保持 `flowi4_oif` 约束，内核 `fib4_rule_suppress` 会压制 `table 2022` 的结果回落到 `netd` 物理表，使 DNAT 后的明文查询直接从 `wlan0`/`rmnet` 出去（真机 `ip route get 172.19.0.2 oif wlan0 mark 0x400000` 返回 `via 192.168.1.1 dev wlan0` 实证）。链内放行 `-o lo` 与 `-o <tunIface>` 后仅对 `-m conntrack --ctstate DNAT` 的包 `DROP`：按 conntrack DNAT 状态而非目的地址匹配，核心自身上游查询与排除应用的直连查询从未被 DNAT，因此即使 `dns_address` 指向外部解析器（如 `223.5.5.5`）也零误杀；钩子仅匹配 `udp/53` 与 `tcp/53`（`REDIRECT` 后的 TCP 端口已改写，不会进入本链）。TUN 接口名无法解析（未配置 `interface_name` 且地址扫描失败）时**跳过安装**而非安装无 `-o <tunIface>` 豁免的链，否则会把所有成功重路由的 DNS 黑洞；安装失败（非取消）为非致命告警并回滚该链。
  - `narabox-mss-out` / `narabox-mss-in`（IPv4 & IPv6 `mangle OUTPUT 第 1 位` / `mangle PREROUTING 第 1 位`，`--tcp-mss N`，默认 `1160`，`0` 关闭）：仅对守护进程自身（`-m owner --uid-owner 0`）的 TCP SYN 设置独立 connmark 位 `0x10000000/0x10000000` 并在 `mangle OUTPUT` 直接 `TCPMSS --set-mss N`，同时在 `PREROUTING` 对带该 connmark 位的 SYN 再次钳制，用于在路径 MTU 远小于链路 MTU（实测约 1240 字节）且内核 `tcp_mtu_probing=0` 时避免 Go `crypto/tls` 的 ~1.6 KB ML-KEM ClientHello 首个满尺寸段被丢弃导致的 `EOF`。其他应用（非 UID 0）的 MSS 完全不受影响；失败为非致命告警并回滚该链。
  - `narabox-v6-blk`（IPv6 `filter OUTPUT`，仅 `--block-ipv6-data` 时安装）：在关闭 TUN IPv6 时阻止缓存 AAAA 与 QUIC 等非 DNS IPv6 流量直出物理网卡。放行 `-o lo`、`::1/128`、`ff00::/8`、核心 `outputMark`/`resetMark`、排除 UID、ICMPv6 NDP/MLD 类型 `130, 131, 132, 133, 134, 135, 136, 137, 143`（覆盖局域网全局单播 NS/NA，防止邻居表 STALE 与回环风暴）以及链路本地 DHCPv6（`fe80::/10` UDP `546 -> 547`）；跳过端口 53（留给 `narabox-dns-v6blk`）；对其余 `! -o lo -p icmpv6` 静默 `DROP`（禁止 `REJECT` 引发 ICMPv6 Type 1 回环），TCP 以 `REJECT --reject-with tcp-reset`、其余非 TCP 以 `REJECT --reject-with icmp6-no-route` 加速 Happy Eyeballs 立即降级 IPv4。
  - 兼容性说明：仅在非 `auto_redirect` 且未配置有效 `route.default_mark`（`0` 或命中 Android 保留位）时才会自动附加 `--uid-owner 0 -j RETURN` 兜底防自回环；配置有效 `default_mark` 或启用 `auto_redirect` 时，UID 0 严格遵循 `exclude_uid`（对应 Android 侧 `tunRootProcessPolicy`）。
  - 规则安装优先调用同目录的 `iptables-restore --noflush -w 2` / `ip6tables-restore --noflush -w 2` 以单次原子事务提交整条链（大幅降低多排除应用时的 fork 耗时与超时风险）；在 Android 6–8（iptables 1.4.20–1.6.1）遇 `Bad argument`/`unknown option`/`Can't open 2` 等不支持 `-w 2` 错误时，`runIptablesContext` 与 `runIptablesRestoreContext` 自动依次回退至 `-w` 与无 `-w` 参数；若 `*-restore` 因 `ctx` 取消或 xtables 锁争用失败则立即中止（不额外触发冗余 `deleteChainFully`，交由上层 `r.cleanup()` 统一清理），顺序回退在 `-N` 遇取消或锁冲突时同样短路返回；`deleteChainFullyContext` 先执行单次 `-w 2 -t <table> -S <chain>` 探测（链不存在则直接返回 `true`），遇取消或锁冲突立即返回 `false` 短路；其余不支持场景仅在 `deleteChainFully()` 确认清净旧链后再回退逐条 `iptables` 调用（避免脏链叠加重复 `OUTPUT` 跳转）。`cleanup()` 与 `cleanupIPv6Nat()` 均追踪 `netlinkRuleDel`/`netlinkRouteDel` 错误（仅忽略 `ENOENT`/`ESRCH`）并保留失败条目（`cleanupIPv6Nat()` 清理失败同样立即写入 `root-tun-dns.dirty` 并在存在未删规则时持久化 `root-tun-dns.rules`），`cleanupPersistedRulesFile()` 校验非常规文件、删除错误、32 轮上限与 `scanner.Err()` 并将未删净的历史规则保留到 `uncleanedPersistedRules`（后续 `saveRulesFile()` 合并写盘而不覆盖丢失），任一环节未清净均保留 `root-tun-dns.rules` 与 `root-tun-dns.dirty`（`hasPersistedState()` 同步检查 `.tmp`）。清理阶段同时删除 `udp/53`、`tcp/53` 与历史无条件 `OUTPUT` 跳转。外部命令单次带 **15 秒超时**（`iptablesCommandTimeout`）及 **1 秒 `WaitDelay`**（防止包装脚本留下子进程占用输出管道导致无限挂起）。安装阶段整体受 **`iptablesSetupBudget = 8s`** 约束（随请求 `ctx` 取消），清理阶段受 **`iptablesCleanupBudget = 5s`** 约束（`cleanup()` 内共享同一 deadline）；`ndc` 刷新 DNS 缓存带 2 秒超时；删除链有界重试最多 `32` 轮（`maxChainDeletePasses`）。Android 侧 `stopInternal` 等 `SIGTERM` 9 秒（覆盖 5s iptables + 1s gRPC + 2s ndc 及余量后再 SIGKILL），`onDestroy` 在独立线程中最多等 15 秒（避免主线程 ANR），异常超时仍由残留 cleanup/看门狗兜底。
- **残留记录与清理文件**：
  - 安装的路由规则会写入 `<base-dir>/root-tun-dns.rules`（每行格式：`inet|inet6 <priority> <table> <dst_prefix>`、外部 `dns_address` 经 mangle 打标的 `inet_mark|inet6_mark <priority> <table> <fwmark> <dst_prefix>`、mangle 不可用回退的 `inet_goto|inet6_goto <priority> <goto_priority> <fwmark> <dst_prefix>` 及无 `auto_route` 锚点的 `inet_nop|inet6_nop <priority>`，合并保留未删净历史规则，先以 `O_NOFOLLOW` + regular file 校验写 `.tmp` 再原子 `rename`；写/重命名失败会打 Warn）。首次启动执行 `cleanup()` 时会先以 `O_NOFOLLOW` + 普通文件校验读取并逐条 `netlinkRuleDel` 清除持久化文件中的残留内核规则，仅在链清理无超时且无 xtables 锁冲突时删除 `root-tun-dns.rules` 与 `root-tun-dns.dirty`；若清理失败则保留 `root-tun-dns.rules` 并写入 `root-tun-dns.dirty`（`O_NOFOLLOW`），确保 Android 侧即使观测到 `SIGTERM` 退出仍触发兜底脚本清扫。
  - Android 端启动前如果检测到 `root-tun-dns.rules`、`root-tun-dns.rules.tmp`、`root-tun-dns.dirty`、`root-tun.state`、`root-tun.pid`、`command.sock`、`root-stderr.log` 或旧状态文件残留，会执行 `runResidualCleanupShell()` 清理上次异常崩溃或清理失败留下的路由/规则（整段脚本包在 POSIX 子 shell `( ... )` 内防止顶层 `exit` 杀死 libsu 常驻 `su`，无 `awk` 依赖，通过 `ipt_exec`/`restore_apply` 自动兼容 Android 6–8 `-w 2` 回退、清理全部 10 条 `narabox-*` 链含 `mangle/narabox-dns-mark`、`mangle OUTPUT/PREROUTING narabox-mss-out`/`narabox-mss-in`、IPv4 `mangle POSTROUTING narabox-dns-v4guard`、IPv6 `mangle POSTROUTING narabox-dns-v6guard` 与 `filter/narabox-v6-blk`、跳过 `sing-box-*` 链内规则仅删外部钩子跳转、校验 `after_dump` 全部非零退出码、在删 `pref 1` 与 `32768` 前清空其引用的自定义随机路由表，再按 `del_persisted_rule` 有界 32 轮删除持久化策略规则并透传真实 `clean_rc` 退出码）；`root-tun.lock` 有意保留下次复用。
  - 每次核心启动、停止、重载、回滚后都会尝试调用 `ndc resolver flushdefaultif` / `flushnet <netId>` 刷新 Android DNS 缓存（提取 `netId` 直接校验 `rule.Mark != 0` 与掩码覆盖，不依赖 `sagernet/netlink` 未置位的 `MarkSet`；找不到 `ndc` 或在 Android 10+ 遇到 `500`/`Command not recognized` 时原子缓存并跳过后续冗余 fork）。

## 5. App UID 看门狗、运行时内存与日志治理

仅在 **`runtime.GOOS == "android"`** 时启用以下运行时治理（UID 看门狗需同时传 `--uid >= 0`）：

- **运行时默认调优**：未显式设置环境变量时默认应用 `GOGC=50` 与 `GOMAXPROCS <= 4`（退出时恢复原值），降低多核手机上的 RSS 与 `/dev/tun` 线程开销；进程启动时提升 `RLIMIT_NOFILE`。
- **UID 存活巡检**：活跃期每 10 秒巡检一次 App 存活状态，进入 Android Doze 休眠期自动退避至每 60 秒一次（减少 83% 待机唤醒，唤醒信号到达时立即恢复 10 秒间隔）：优先缓存上次命中的 PID 做单次 `syscall.Stat("/proc/<pid>")`（0 堆分配），仅在首次或缓存 PID 退出时用无排序 `Readdirnames(-1)` 回退扫描 `/proc`。
- **内存回收与启动后一次性瘦身**：同节拍内复用 `idleHeapTrimmer`（零额外 goroutine/定时器，复用 `[1]metrics.Sample` 零切片分配）：
  - 启动或热重载成功 15 秒后一次性调用 `trimNow()`（`debug.FreeOSMemory()` + Bionic `PurgeNativeMemory()`），及时释放冷启动加载规则集/GEO 数据产生的峰值堆页；
  - 稳态运行期间通过无 STW 的 `runtime/metrics` 读取 `/memory/classes/heap/free:bytes`，当活跃连接归零或较峰值骤降且空闲堆 `>= 6 MiB`（冷却 60 秒），或在稳态低连接（`<= 8` 条常驻推送连接）下空闲堆持续 `>= 12 MiB`（冷却 120 秒）时触发回收。
- **`root-stderr.log` 2 MiB 有界截断**：Android 以 `>>`（`O_APPEND`）重定向守护进程标准错误输出；同节拍巡检文件体积超过 2 MiB 时经 `truncateOversizedFileAppend()` 原子截断并保留尾部 64 KiB 对齐日志与截断横幅（当 `f.ReadAt()` 因 `O_WRONLY` 返回 `EBADF` 时，通过 `/proc/self/fd/<fd>` 只读重开同一 inode 读取尾部，杜绝截断失尾与路径竞争）。
- 连续 **3 次**（约 30 秒）都查不到该 UID 的任何进程时，认为 App 已被强制停止或卸载，主动触发 `ServiceStop()` 清理退出，避免 root TUN 在后台变成“孤儿进程”永久接管网络。
- 如果 `/proc` 目录读取失败，视为“进程仍存在”，不会误杀守护进程。

## 6. 不支持/受限的能力

`naraboxRootHandler` 显式关闭了部分桌面/客户端专属能力，调用方不要依赖：

- `SystemProxyStatus` 永远返回 `{Available: false, Enabled: false}`；`SetSystemProxyEnabled` 为空操作。
- `ConnectSSHAgent` 返回 `-1` 与错误（root 守护进程不提供 SSH agent 转发）。
- `TriggerNativeCrash` 返回错误（不提供测试崩溃注入）。
