# `narabox-root` Root TUN 守护进程说明

`narabox-root` 是本 fork 新增的一个**隐藏** cobra 子命令。代码按职责拆分在同目录的 5 个文件里（全部带 `//go:build linux`，`GOOS=android` 会自动满足该 tag）：`cmd_narabox_root.go`（命令与生命周期入口）、`narabox_root_service.go`（gRPC handler 与回滚）、`narabox_root_dns_config.go`（纯配置解析）、`narabox_root_dns_hijack.go`（iptables/netlink 安装清理）、`narabox_root_sys.go`（看门狗与文件归属）。

它解决的问题是：在不启动 Android `VpnService` 的情况下，以 **root 权限直接创建 TUN 网卡并接管系统路由与 DNS**，从而让非 VPN 模式（或直接 Root 模式）也能跑完整 sing-box 核心。

## 1. 启动命令与参数

在 Android 上由 `clients/android/.../bg/RootDaemonController.kt` 通过 `su` 调用，形式如下：

```bash
libboxcore.so narabox-root \
  --config-file /data/data/io.narabox.android/files/runtime-root.json \
  --base-dir /data/data/io.narabox.android/files \
  --working-dir /data/data/io.narabox.android/files/working \
  --temp-dir /data/data/io.narabox.android/cache \
  --uid <AppUID> \
  --gid <AppGID> \
  --pid-file /data/data/io.narabox.android/files/root-tun.pid \
  --log-max-lines 3000
```

| 参数 | 必填 | 说明 |
| --- | --- | --- |
| `--config-file` | 是 | 编译后的 sing-box JSON 配置路径（也兼容 `-c`/`--config` 作为回退）。启动后会先转成绝对路径再切换工作目录 |
| `--base-dir` | 是 | 控制面目录。`command.sock` 与残留清理用的 `root-tun-dns.rules` 放在这里 |
| `--working-dir` | 是 | 工作目录（进程会 `chdir` 到这里）。缓存与 rule-set 文件存放处，退出时会递归 `chown` 回 `--uid`/`--gid`（**跳过符号链接**） |
| `--temp-dir` | 否 | 临时目录，默认取 `os.TempDir()`（Android 上需显式指定到 App 私有目录） |
| `--uid` / `--gid` | 建议传 | App 的 UID/GID，用于 `chown command.sock`、文件归属，以及 **Android UID 看门狗** |
| `--pid-file` | 否 | PID 文件路径，正常退出时删除 |
| `--log-max-lines` | 否 | `StartedService` 环形日志缓冲行数，默认 `3000` |

## 2. 控制通道（command.sock）

守护进程在 `<base-dir>/command.sock` 监听 Unix Domain Socket：

- 单实例保护：在 `<base-dir>/root-tun.lock` 上持有 `flock(LOCK_EX|LOCK_NB)` 独占锁（进程退出自动释放，锁文件本身保留）。第二个实例启动会直接以 `another narabox-root instance is already running` 失败退出，不会 unlink 已运行实例的 socket、覆盖 PID 文件或争抢同名 iptables 链。
- 权限：`umask(0o077)` 创建，随后 `chown <uid>:<gid>`（`--uid`/`--gid` 任一传入即可，未传的一方保持原属主）并 `chmod 0660`，只允许 root 和 App 自己访问。
- 协议：gRPC，注册了两个上游服务外加标准健康检查：
  - `daemon.StartedService`：查询状态、连接列表、日志流等（与 libbox 客户端同一套接口；不包含重载/停止方法）。
  - `daemon.ManagedService`：`ReloadService` / `StopService` 等托管服务接口。
  - `grpc_health_v1.Health`：`StartedService` 和 `ManagedService` 均报告 `SERVING`。
- 客户端连接约定：Android 侧 libbox 的命令客户端默认拨 `<basePath>/command.sock`（`basePath` 为 `filesDir`），与 root 专用的 `<filesDir>/root-tun/command.sock` 不同。Root TUN 运行期间由 `RootDaemonController` 调用 Go 侧新增的 `libbox.SetCommandSocketPath`（实现在 `experimental/libbox/command_socket_override.go`）把客户端拨号路径切到 root socket；退出/停止时传空字符串恢复默认。

**与 Android 客户端的握手方式**：Android 端没有走复杂协议去发现进程，而是轮询等待 `command.sock` 出现并检查 `/proc/<pid>/cmdline` 包含 `narabox-root`；若进程提前退出，会读取 stderr 日志尾部（`root-stderr.log` / 重定向输出）并抛错清理。

## 3. 重载、停止与回滚

支持四种生命周期触发方式：

| 方式 | 行为 |
| --- | --- |
| 信号 `SIGHUP` | 在独立 goroutine 中调用 `ServiceReload(ctx)`（不阻塞信号循环，SIGTERM/ServiceStop 仍能及时响应；多次 SIGHUP 由 `reloadMu` 串行化），从 `--config-file` 重新读取配置 |
| gRPC `ManagedService.ReloadService` | 重新读取 `configPath` 并应用 |
| 信号 `SIGINT` / `SIGTERM` | 走 `cleanup()` 完整退出：置 `stopping` 并 cancel 上下文以打断在途重载 → 停 TUN/核心 → 清理 iptables → 优雅停 gRPC（超时 1 秒强停）→ 刷 DNS 缓存 → 删 socket/PID → `chown` 工作目录 |
| gRPC `ServiceStop` / App 触发停止 | 置 `stopping`、cancel 上下文并关闭 `stopChan`（`sync.Once` 保护），触发与 SIGTERM 相同的 `cleanup()` 流程 |

**配置回滚机制（`applyConfigLocked`）**：

1. 每次 reload 由 `reloadMu` 串行化，停止中（`stopping.Load()`）直接拒绝。
2. 应用新配置前先清理当前 DNS 劫持规则，调用 `StartOrReloadService` 启动/重载核心，再按新配置重建 DNS 劫持。
3. 如果核心启动失败或 DNS 劫持建立失败，会自动回滚到内存中的 `lastGoodConfig`（上一次确认可用的配置，初次启动成功后写入）；没有 `lastGoodConfig` 可用时关闭服务并返回错误，不会谎报“已回滚”。
4. 回滚也失败时才关闭核心服务；**因此 `CloseService()` 不能用 `sync.Once` 包住**（它自身幂等，但一次失败的 rollback 关闭后 daemon 可能还要继续跑）。
5. 启动失败路径（`failCleanup`）与正常退出一样会在 `--uid`/`--gid` 已传时对 `working-dir` 递归 `chown`（跳过符号链接），避免 root 新建的缓存文件留给非 root 的 VPN/NORMAL 模式；未尝试过 DNS 劫持时不会额外拉起 iptables。

**废弃配置项不会导致 fatal 退出**：`narabox-root` 启动时故意**不注册 `adapter.PlatformInterface`**，与 libbox/boxdd 对齐，让 `daemon` 的 deprecated collector 把废弃字段警告汇报给 UI，而不是像普通 CLI 那样通过 stderrManager 直接 `fatal` 退出。修改这块逻辑时不要把 `adapter.PlatformInterface` 加回去（否则 TUN 会走平台接口分支，而不是原生 Linux/Android `auto_route`/`auto_redirect`）。

## 4. DNS 劫持实现细节

sing-box 的 `dns_mode: hijack` 在普通 Linux 下由 tun 栈处理，但在 Android Root 模式下需要 `narabox-root` 自己补齐 iptables 规则（`rootDnsHijack`）。

- **触发条件**：解析 JSON 中第一个 `type == "tun"` 的 inbound，要求其 `auto_route` 或 `auto_redirect` 为真（或者显式指定了 `dns_mode`），且计算出的 `dns_mode` 为 `hijack`（`auto_route: true` 时 `dns_mode` 默认为 `hijack`）。不满足条件则不装 iptables 规则。
- **地址与标记对齐上游 sing-tun**：
  - TUN DNS 地址优先取 `dns_address`（严格过滤，与 sing-tun 行为一致），未指定时取 `address` 对应网段的 `.Next()`（仅当该地址族有 TUN 前缀时）。
  - `fwmark`：默认 `0x04000000`（`defaultRootTunMark`），Android 保留掩码 `0xE31FFFFF` 用于避让系统标记。
  - 自动排除 `exclude_uid` / `exclude_uid_range` 与自身 App UID，避免代理循环。
- **iptables 链**：
  - `narabox-dns-out`：IPv4/通用 DNS 输出重定向链。
  - `narabox-dns-v6blk`：IPv6 DNS 阻断链（用于未走 NAT 的 IPv6 侧防泄漏/策略阻断）。mark 豁免与上游 `sing-tun` 的 `configureMarks`/`packetMarkMask` 对齐：Android 使用 `input|output|reset|tproxy` 掩码，非 Android 使用 output 专用掩码与全掩码。仅当存在可用 IPv4 DNS（`dns4`）时才在 IPv6 NAT 失败后回退到阻断，避免 IPv6-only TUN 被断 DNS；`ip6tables` 缺失或存在多个 tun hijack inbound、使用包名/MAC/接口过滤时会打 Warn 日志（这些过滤不会体现在 owner 豁免规则中）。
  - 程序通过 `runIptablesContext`（基于 `exec.CommandContext`）调用外部 `iptables`/`ip6tables`，单次调用带 **15 秒超时**（`iptablesCommandTimeout`）及 **1 秒 `WaitDelay`**（防止包装脚本留下子进程占用输出管道导致无限挂起）；删链/清理额外受整体预算 **`iptablesCleanupBudget = 5s`** 约束（`cleanup()` 内三条链共享同一 deadline，防止 iptables 卡死拖住 `reloadMu` 或退出清理）；`ndc` 刷新 DNS 缓存带 5 秒超时。删除链时做有界重试（最多 `32` 轮，`maxChainDeletePasses`）。Android 侧 `stopInternal` 等待 `SIGTERM` 的时间已放宽到 6 秒以覆盖该清理预算。
- **残留记录与清理文件**：
  - 安装的路由规则会写入 `<base-dir>/root-tun-dns.rules`（每行格式：`inet|inet6 <priority> <table> <dst_prefix>`，先写 `.tmp` 再原子 `rename`）。
  - Android 端启动前如果检测到 `root-tun-dns.rules`、`root-tun.state`、`root-tun.pid`、`command.sock` 或旧状态文件残留，会执行 `runResidualCleanupShell()` 清理上次异常崩溃留下的路由/规则。
  - 每次核心启动、停止、重载、回滚后都会调用 `ndc resolver flushdefaultif` 刷新 Android DNS 缓存（找不到 `ndc` 时静默跳过）。

## 5. App UID 看门狗

仅在 **`runtime.GOOS == "android"` 且 `--uid >= 0`** 时启用：

- 每 5 秒扫一次 `/proc/<pid>` 的 `Stat_t.Uid`，检查是否还有该 UID 的存活进程。
- 连续 **3 次**（约 15 秒）都查不到该 UID 的任何进程时，认为 App 已被强制停止或卸载，主动触发 `ServiceStop()` 清理退出，避免 root TUN 在后台变成“孤儿进程”永久接管网络。
- 如果 `/proc` 目录读取失败，视为“进程仍存在”，不会误杀守护进程。

## 6. 不支持/受限的能力

`naraboxRootHandler` 显式关闭了部分桌面/客户端专属能力，调用方不要依赖：

- `SystemProxyStatus` 永远返回 `{Available: false, Enabled: false}`；`SetSystemProxyEnabled` 为空操作。
- `ConnectSSHAgent` 返回 `-1` 与错误（root 守护进程不提供 SSH agent 转发）。
- `TriggerNativeCrash` 返回错误（不提供测试崩溃注入）。
