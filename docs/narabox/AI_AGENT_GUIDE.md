# NaraBox Fork — AI Agent 开发规范（严格版）

> **适用对象**：所有在本仓库（含 `clients/android` 子模块）执行代码编写、修改、重构、修复、升级依赖、提交等操作的 AI Agent / 编码助手。
>
> **效力**：本文件中的「红线规则」优先级高于你自身的通用编码习惯、上游教程或“顺手优化”的冲动。违反红线视为任务失败，必须回滚违规改动。
>
> **文件命名说明**：上游 `.gitignore` 明确忽略了根目录的 `AGENTS.md` 与 `CLAUDE.md`。为确保本规范能被 Git 跟踪、随仓库分发，统一存放在 `docs/narabox/AI_AGENT_GUIDE.md`。如果用户本地另有 `AGENTS.md` / `CLAUDE.md`，其中的要求不得与本文件的**安全与 CI 红线**冲突。

---

## 0. 第一红线：暂不做 CI 更改（必读）

**【当前阶段明确标注：本 Fork 暂不做 CI 更改】**

上游继承来的 `.github/workflows/`（如 `lint.yml`、`test.yml`、`build.yml`）只在 `oldstable / stable / testing / unstable` 等分支 push 时触发，本 fork 的日常开发分支（`feat/1.15.0-beta.8` 等）不会自动触发 CI。**这是当前已知的、被人为接受的现状，不是让你去修的 Bug。**

未经用户在当前任务中**明确、单独地口头/文字授权**，你**绝对禁止**：

1. 新增、修改、重命名、删除 `.github/**` 下任何文件（包括 `workflows/*.yml`、`ISSUE_TEMPLATE/*`、actions 配置）。
2. 修改 `.github/workflows/lint.yml` 或 `test.yml` 中的 `branches:` 触发条件，试图“修好 fork 分支不跑 CI”的问题。
3. 修改 `Makefile` 中的 CI 专用目标（如 `ci_build`）或 `release/` 下供 CI 调用的构建脚本逻辑以适配 CI 行为。
4. 新建其他 CI 配置（如 `.gitlab-ci.yml`、`azure-pipelines.yml`、Jenkinsfile 等）。
5. 以“跑一下 GitHub Actions 验证”为由执行 `git push` 或触发远端 workflow。

**正确做法**：放弃“靠 CI 兜底”的想法，把所有验证放在**本地**完成（见第 6 节），并在最终回复中如实汇报本地命令的执行结果。若发现只有 CI 才能复现的问题，**报告给用户并停止**，不要顺手改 workflow。

---

## 1. 先认清边界：哪些是上游代码，哪些是 Fork 定制

动手前必须先确认改动落在哪一层。本 fork 的核心定制清单（`git diff v1.15.0-beta.8..HEAD`）目前仅包含：

| 文件/目录 | 性质 | 修改约束 |
| --- | --- | --- |
| `cmd/sing-box/cmd_narabox_root.go` | Fork 自有（薄 cobra 入口，委托 `experimental/naraboxroot.Run`） | 仅负责 CLI flag 解析与转发 |
| `experimental/naraboxroot/` | Fork 自有共享包（`run.go`、`service.go`、`dns_config.go`、`dns_hijack.go`、`sys.go`、`memory_android.go`、`memory_other.go`、`cgo_export_android.go`、`*_test.go`） | 主要战场，须严格遵守第 3、4 节约束；C 导出 `narabox_run_root` 供 `libbox.so` 复用 |
| `experimental/libbox/ffi.json` | 构建配置微调（`build.tags` 与上游完全一致，仅将 NDK 版本提取为 `${NDK_VERSION}` 变量） | 仅构建配置 |
| `experimental/libbox/narabox_root_android.go`、`memory_narabox_android.go`、`memory_narabox_other.go`、`narabox_helpers.go` | Fork 自有扩展：空白导入 `naraboxroot` 导出 `narabox_run_root`、Bionic 原生堆页回收 `purgeMemory`、无断连 DNS 刷新 `CommandServer.ResetDNS()` | 独立文件，不触碰上游 libbox 实现 |
| `experimental/libbox/command_socket_override.go` + `command_socket_unix.go` + `command_socket_override_test.go` | Fork 自有最小补丁：`SetCommandSocketPath` 让 Android Root TUN 的 standalone 命令客户端能拨到 `<filesDir>/root-tun/command.sock`（默认空值完全走原 `<basePath>/command.sock`，对 VPN/NORMAL 零影响） | 注意 `command_socket_unix.go` 是**被修改的上游文件**（未来合并上游需处理冲突）；仅此一处允许修改 libbox 拨号路径。所有 Root TUN 入口/退出路径必须成对调用/恢复 override（Kotlin 侧 `RootDaemonController.applyCommandSocketPath` 已封装，勿绕过） |
| `.gitmodules` | 指向 Android fork | 不要改动其他三个子模块 URL |
| `clients/android` | Git 子模块（独立仓库，含 `scripts/narabox_launcher.c` 轻量启动器、`override/`、`LocalBackupManager.kt` 等） | 遵循第 5 节 Android 专项规则与两层提交规则 |

> **上游零触碰基线**：`option/`、`route/`、`daemon/`、`protocol/`、`.github/` 目录与上游 `v1.15.0-beta.8` 保持**逐字节一致（0 diff）**。原因：上游在 `C.IsAndroid && platformInterface != nil` 时强制开启 `FindLevelOwner` 是 Android VPN 按应用代理所依赖的原版行为；而 `narabox-root` 不注册 `adapter.PlatformInterface`（为 nil），上游原生 `bool` 逻辑在 Root TUN 下天然满足需求，无需改上游结构体。

**隔离原则（防止污染上游行为）**：

- NaraBox 专属逻辑必须收敛在 `experimental/naraboxroot/`、`cmd/sing-box/cmd_narabox_root.go`（带 `//go:build linux`）或 Android 的 `override/`、`RootDaemonController` 等定制模块中。
- **普通 libbox（VpnService 非 Root 模式）与上游 NORMAL/VPN 模式的行为不得改变**。任何影响 `experimental/libbox/`、`daemon/` 默认行为的改动，必须证明对非 Root 路径零副作用。
- **禁止**在 `narabox-root` 的 context 中注册 `adapter.PlatformInterface`。这是刻意设计的：不注册才能走上游原生 Linux/Android TUN `auto_route`/`auto_redirect`，并让废弃配置项走 `deprecated collector` 上报给 UI 而不是 fatal 退出。
- **禁止**把废弃配置项改回 `log.Fatal` 直接崩溃退出（fork commit `74b2839e7` 专门修过这个问题）。

---

## 2. 绝对禁止事项（安全与仓库卫生红线）

1. **禁止提交任何构建产物与本地私密配置**：
   - `*.aar`、`*.jar`、`*.so`（含 `libboxcore.so`）、`*.exe`、`sing-box`、`build/`、`dist/`。
   - `clients/android/local.properties`、`release.keystore`、任何私钥/证书、`root-stderr.log`、`*.db`、`*.srs`。
   - 含真实代理节点、订阅链接、密码的 JSON 配置文件。
   - 提交前必须执行 `git status --short` 和 `git -C clients/android status --short` 逐行核对。
2. **禁止破坏跨平台编译**：
   - 核心仓需要同时通过 `linux`、`android`、`darwin`、`windows` 编译。任何仅在 Linux/Android 可用的 syscall、`netlink`、iptables 代码必须放在带 `//go:build linux`（必要时 `linux || android`，注意 Go 中 android 自动满足 linux tag）的文件中；如有跨平台调用方，必须配套 `//go:build !linux` 的 `_stub.go`。
   - `cmd_narabox_root.go` 现有的 `//go:build linux` 不得删除。
3. **禁止依赖第三方魔改或升级核心依赖版本来“碰运气修编译”**：
   - 不得擅自修改 `go.mod` / `go.sum` 中的 `github.com/sagernet/*` fork 依赖版本（`sing-tun`、`sing-quic`、`quic-go`、`gvisor`、`sing` 等）。这些版本与上游代码严格绑定。
   - 不得改动 `release/LDFLAGS`（含 `-checklinkname=0`）或去掉构建 tags 里的 `badlinkname`。项目有 60+ 处 `go:linkname`，去掉 `-checklinkname=0` 会直接链接失败。
4. **禁止对 `option/`、`route/`、`daemon/`、`protocol/` 重新引入分叉**：
   - `option/`、`route/`、`daemon/`、`protocol/` 当前与上游 `v1.15.0-beta.8` 零 diff，**严禁**把 `FindProcess` 再改成 `*bool`、严禁在 `route/router.go` 加私有分支，也不要把上游 `bool` 改成 `*bool` 或往 `RouteOptions`/`InboundOptions` 塞私有字段。
   - 如 `narabox-root` 确需特殊配置解释，只允许在 `experimental/naraboxroot/`、`cmd/sing-box/cmd_narabox_root.go` 或启动前的配置预处理里完成，不得修改上游解析与路由判断。
5. **禁止危险系统操作**：
   - 不得在本机或测试设备上执行未经用户确认的 `iptables -F`、清空整张路由表、杀非本 daemon 管理的进程、或清理 `/data/adb` 下非 narabox 文件。
   - 写文件/删链代码必须只作用于 `narabox-*` 自有链和传入的 `--base-dir` / `--working-dir` 目录内。

---

## 3. Go 编码规范（严格对齐上游风格）

### 3.1 格式化、Import 分组与 `modernize` 风格

必须完全符合上游 `.golangci.yml` 中的 `gofumpt`、`gci` 与 `modernize` 规则。Import 必须严格按以下**三组顺序**排列，**组间必须空一行**（`custom-order: true`；注意 `gofmt` 不会校验 `gci` 组间空行，本机未安装 `golangci-lint` 时提交前必须人工核对）：

```go
import (
	// 第 1 组：Go 标准库
	"context"
	"os"

	// 第 2 组：所有 github.com/sagernet/ 前缀的包（含本仓库和 sing-tun 等）
	"github.com/sagernet/netlink"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-tun"
	"github.com/sagernet/sing/common"

	// 第 3 组：其余第三方依赖
	"github.com/spf13/cobra"
	"golang.org/x/sys/unix"
)
```

- **上游 Go 1.26+ / `modernize` 风格**：计数循环优先写 `for range N`（而非 `for i := 0; i < N; i++`）；使用 `any` 而非 `interface{}`；优先使用标准库 `slices`/`maps` 与内建 `min`/`max`；**禁止**把 `omitempty` 顺手改成 `omitzero`（`.golangci.yml` 明确禁用，两者 JSON 语义不同）。

常用缩写别名保持上游习惯（可以模仿现有文件）：
- 异常：`E "github.com/sagernet/sing/common/exceptions"`
- 常量：`C "github.com/sagernet/sing-box/constant"`
- JSON：`"github.com/sagernet/sing/common/json"`（注意上游大量使用 `sing/common/json` 而非标准库 `encoding/json` 做配置解析；`json.RawMessage` 在 `cmd_narabox_root.go` 中沿用现有 import 即可，不要半文件混用两套 JSON 类型）。

### 3.2 错误处理、取消与回滚对称性

- 错误构造/包装统一使用 `E.New(...)`、`E.Cause(err, ...)`，不要使用 `fmt.Errorf("...: %w")` 混入上游代码。
- 错误文案小写开头、不带句号，例如 `"read config for reload"`。
- 清理动作（`cleanup()`、`closeServices()`、`removeRulesFile()`）尽量设计为**幂等**：重复调用不报错、不产生副作用。
- 清理路径上可以忽略非关键错误（`_ = os.Remove(...)`），但核心步骤失败必须记录日志或向上传递，不允许静默吞掉导致 iptables 残留。
- **`CloseService()` 不得用 `sync.Once` 保护**：它内部已经幂等；如果用 `sync.Once` 包死，reload 失败回滚后再次关闭会失效（这是代码里已有注释强调的坑）。
- **取消、状态标记与回滚对称铁律（源于重载丢 DNS 劫持、IPv6 超时残留与清理超时漏删审查）**：
  - 带 `ctx` 的多阶段安装/重载函数（如 `applyConfigLocked`、`rootDnsHijack.setup`），**拆除旧状态前必须先检查 `ctx.Err()`**；若在拆完旧规则后发现 `ctx` 已被取消且非停止态，必须恢复旧配置（`lastGoodConfig`）的 DNS 劫持，禁止把仍在运行的服务置于无 DNS 劫持状态。
  - 多阶段安装中途（例如 IPv4 已生效、IPv6 超时/取消）返回错误前，**必须调用 `r.cleanup()`** 撤销已安装的规则/路由。
  - **`cleanup()` 的跳过优化标记必须以完成成功为前提**：`cleaned`、`initialCleanDone` 等用于跳过后续清理/重复 fork 的布尔状态，**仅当本次清理未超时、未取消且未发生 xtables 锁错误（`exit status 4`/`xtables lock`）时才允许置为 `true`**；且安装任一链之前必须先置位对应的 `*Touched` 标志，清理失败时按链记录 `*Dirty` 阻止 `setup()` 在旧链未删净时叠加重复 `OUTPUT` 跳转，确保安装中途失败或锁争用时不会残留或重复插入跳转。
  - `rollbackConfigLocked` 在进入回滚或因无 `lastGoodConfig`/回滚失败而关闭服务时，**必须先清理失败尝试留下的 DNS 劫持规则**；若回滚恢复了旧实例且当前处于 Doze 暂停态（`desiredPaused.Load()`），**必须为回滚实例重新应用暂停**。
  - 从启用 DNS 劫持（含双栈 `auto_redirect` 原生劫持，由 `autoRedirectHijackActive` 跟踪）重载为关闭 DNS 劫持时，重载成功后同样必须刷新 Android DNS 缓存（`ndc resolver flushdefaultif`），避免旧的假 DNS 缓存残留。
  - 注意上游 `daemon.StartedService.StartOrReloadService(ctx, ...)` 派生实例生命周期使用的是服务内部 `s.ctx` 而非调用方 `ctx`，调用方 `ctx` 超时不会自动中断正在执行的 `box.New`/`instance.Start`；因此外层必须做超时后的状态收敛与回滚。
- **对齐上游 `sing-tun` 禁止臆测**：凡镜像上游 `sing-tun` 状态机（如 `enableIPv6`、`tproxyEnabled()`、`configureMarks()`、`packetMarkMask()`）的逻辑，必须直接对照 `go list -m -f '{{.Dir}}' github.com/sagernet/sing-tun` 源码核实真实判定条件，严禁用间接字段推断（例如用 `!dns6.IsValid()` 臆测 `enableIPv6 == false`，而忽略了“双栈 TUN + 仅 IPv4 `dns_address`”场景）。

### 3.3 并发、信号合并与锁顺序

`naraboxRootHandler` 现有的锁和原子变量分工明确，新增代码不得破坏：

- `reloadMu`：串行化所有配置应用/重载/退出清理；在持有 `reloadMu` 时检查 `h.stopping.Load()`。
- `dnsMu`：保护 `dnsHijack` 的 setup/cleanup，只通过 `setupDnsHijack()` / `cleanupDnsHijack()` 方法加锁，禁止在外部直接碰 `h.dnsHijack`。
- **锁嵌套顺序固定为 `reloadMu` → `dnsMu`**，严禁反序获取，防止死锁。
- `stopOnce`：只用来关闭一次 `stopChan`；停止状态标志用 `stopping atomic.Bool`。
- **信号合并与去重**：`SIGHUP` 重载必须走单 worker + 容量 1 的缓冲通道合并（最多 1 在途 + 1 待执行），禁止每次信号直接新起 goroutine 堆积；`SIGUSR1`/`SIGUSR2`（Doze 休眠/唤醒）必须走独立单 worker（`runPauseWorker`）避免持锁阻塞主事件循环，并结合 `desiredPaused.Swap(...)` 与 `appliedPaused` 去重，避免重复触发 STW GC 与 `FreeOSMemory()`；gRPC `ServiceReload(ctx)` 必须通过 `context.AfterFunc(h.ctx, cancel)` 关联守护进程退出取消并在 `applyConfigLocked` 检查 `stopping`。
- **后台协程退避与退出**：后台 goroutine 必须监听 `ctx.Done()` 或 `stopChan` 退出（参考 `runAppUIDWatchdogWithPause`），不允许无退出的 `for { time.Sleep(...) }` 泄漏协程；Android Doze 期间看门狗须退避到长间隔（`watchdogDozeInterval = 60s`）并在唤醒信号到达时立即恢复活跃间隔。

### 3.4 系统命令、netlink 与路径安全

- 所有外部 `iptables` / `ip6tables` 调用统一走 `resolveBinary` + `runIptablesContext`（保留 stderr 文本包装进 error，带命令超时、`WaitDelay` 与 Android 6–8 `-w 2` → `-w` → 无 `-w` 自动回退），不要自己另写一套 `exec.Command` 拼装；批量安装优先走同目录 `iptables-restore --noflush -w 2`（同样支持 `-w` 回退；遇 `ctx` 取消或 xtables 锁错即中止，其余失败仅在 `deleteChainFully()` 返回 `true` 后才回退逐条执行）；`narabox-dns-*` 钩子跳转必须限定 `-p udp --dport 53` 与 `-p tcp --dport 53`（清理侧同步删除 `udp/53`、`tcp/53` 与历史无条件跳转），owner UID 规则经 `ranges.Merge` 合并（仅在非 `auto_redirect` 且无有效 `default_mark` 时追加 UID 0 兜底，并算术展开 `include_android_user`；**严禁**豁免 `0x20000/0x20000`——Android `netd` 系统 DNS 套接字本身携带 `0x20000`）；**严禁在 `filter OUTPUT`（`narabox-dns-v6blk`）按 `-o <tunIface>` 或 `inputMark`/`tproxyMark` 判定重路由是否成功**（`NF_INET_LOCAL_OUT` 的 `state->out` 在 `mangle OUTPUT` 重路由后不会刷新，误放行或误杀都会发生；`filter OUTPUT` 仅用于拒接 `fe80::/10` 或无 IPv6 DNS 时的全量端口 53，重路由失败防护一律放在 **`mangle POSTROUTING` 第 1 位 `narabox-dns-v6guard`** 中放行 `-o lo`/`-o <tunIface>`/`ff00::/8` 后 `DROP` 滞留的 `inputMark`/`tproxyMark`；IPv4 侧镜像链 **`iptables -t mangle POSTROUTING` 第 1 位 `narabox-dns-v4guard`** 同样防护 `sing-tun` UDP/53 DNAT 与 `narabox-dns-out` DNAT 经 `ip_route_me_harder()` 重路由失败的 `SO_BINDTODEVICE` 泄漏（内核 `fib4_rule_suppress` 会压制 TUN 表回落 `netd` 物理表，真机 `ip route get <dns4> oif wlan0 mark <inputMark>` 可实证），链内放行 `-o lo`/`-o <tunIface>` 后仅 `DROP -m conntrack --ctstate DNAT`——**必须按 conntrack DNAT 状态而非目的地址匹配**（否则外部 `dns_address` 指向真实解析器时会误杀核心自身与排除应用的直连查询），TUN 接口名无法解析时跳过安装（无 `-o <tunIface>` 豁免的链会黑洞全部成功重路由的 DNS））；IPv6 非 DNS 数据阻断链 `narabox-v6-blk` 必须放行 ICMPv6 NDP/MLD（`130, 131, 132, 133, 134, 135, 136, 137, 143`）与链路本地 DHCPv6（UDP `546 -> 547`），其余非 `lo` ICMPv6 静默 `DROP`（禁止 `REJECT` 防回环风暴），非 TCP 流量以 `REJECT --reject-with icmp6-no-route` 加速 Happy Eyeballs 降级；外部 `dns_address` 优先以 `mangle OUTPUT narabox-dns-mark` + 独立 fwmark 位的 `inet_mark`/`inet6_mark` 策略规则作用域化（`mangle` 不可用且 `default_mark != 0` 且 `iproute2_rule_index >= 3` 时回退至 `rulePrio - 1` 的 `fwmark goto` 豁免规则，`default_mark == 0` 或 `iproute2_rule_index <= 2` 时均拒绝安装并回滚以防成环），首次清理须先按 `root-tun-dns.rules`（`O_NOFOLLOW` + 普通文件校验，支持 `inet`/`inet6`/`inet_mark`/`inet6_mark`/`inet_goto`/`inet6_goto`/`inet_nop`/`inet6_nop`）删除内核残留规则并把未删净历史行保留进后续 `saveRulesFile()` 合并写盘；仅在 `cleanOK == true` 时删除 `root-tun-dns.rules` 与 `root-tun-dns.dirty`，清理失败（含 `cleanupIPv6Nat` 失败）必须保留 `root-tun-dns.rules` 并写入 `root-tun-dns.dirty` 通知 Android 侧兜底清扫；首次完整清理完成后，后续清理只对实际激活或触碰过的链（最多 10 条 `narabox-*` 链：7 条旧链 + `narabox-dns-v4guard` + `narabox-mss-out`/`narabox-mss-in`）发起删除，减少无意义 subprocess fork。
- **Android 运行时低开销与日志有界化**：Android 下未显式指定环境变量时自动设置 `GOGC=50`、`GOMAXPROCS <= 4`（退出时恢复）；启动/重载成功后 15 秒借 Watchdog 节拍一次性触发 `trimNow()`（`FreeOSMemory` + Bionic `PurgeNativeMemory`），空闲裁剪阈值收紧为 6/12 MiB 与 120s 冷却；`root-stderr.log` 以 `>>`（`O_APPEND`）追加打开并由 `truncateOversizedFileAppend()` 上限封顶 2 MiB（`f.ReadAt` 遇 `EBADF` 时通过 `/proc/self/fd/<fd>` 只读重开同一 inode 读取 64 KiB 对齐尾部，保留截断横幅）；`ndc resolver` 在 Android 10+ 报 `500`/`Command not recognized` 时原子缓存跳过，且提取 `netId` 禁止依赖 `sagernet/netlink` 从不置位的 `rule.MarkSet`。
- 清理循环必须**有上限**（参考 `maxChainDeletePasses = 32`），严禁 `for { 删链; 如果报错 continue }` 这种可能死循环的逻辑。
- **路径绝对化全覆盖**：只要启动流程会执行 `os.Chdir(absWorkingDir)`，**所有** CLI 传入的路径参数（`--config-file`、`--base-dir`、`--working-dir`、`--temp-dir`、`--pid-file` 等）必须在 `Chdir` 之前全部通过 `filepath.Abs` 规范化。
- **App 可控目录防符号链接提权**：`narabox-root` 以 root 运行，而 `baseDir`/`workingDir` 属于 App UID 可写目录：
  - `chownDirNoFollow`（创建 `baseDir` 后即同步归属给 `--uid/--gid`）与 `chownRecursive` 必须继续使用 `os.Lchown` 并跳过 `ModeSymlink`；
  - 写入 `baseDir` 下的任何文件（锁文件、PID 文件、`root-tun-dns.rules.tmp` 等）必须使用 `os.OpenFile(..., unix.O_NOFOLLOW, ...)` 并校验 `info.Mode().IsRegular()`（参考 `acquireInstanceLock`、`writePIDFile`、`writeRegularFileNoFollow`），**严禁使用会跟随软链接的 `os.WriteFile`**。
- Unix socket 安全基线不得退化：必须在启动并发 goroutine 前，先在暂存路径 `command.sock.tmp` 上以 `umask(0o117)` 原子创建 `0660` socket（不修改并发期全局 `umask`），通过 `os.Lstat` 校验 `ModeSocket` 后用 `os.Lchown` 设属主，待核心与 gRPC server 就绪并复核 `ctx.Err() == nil` 后再原子 `os.Rename` 发布为 `command.sock`。

### 3.5 Lint 纪律（对齐上游 `.golangci.yml` v2）

- 上游 `.golangci.yml`（version 2，Go `1.26`）启用检查器为 `ineffassign`、`staticcheck`（除 `QF1008`/`ST1003`/`QF1001`/`SA4023`）、`unused`、`modernize`（禁用 `omitzero`），格式化器为 `gci`（`standard` → `prefix(github.com/sagernet/)` → `default`，`custom-order: true`）与 `gofumpt`。
- 上游 `Makefile` 的 `lint` 目标会跨 `GOOS=linux`、`GOOS=android`、`GOOS=windows`、`GOOS=darwin` 四个目标执行检查；本 fork 修改或新增的 Go 代码须保证四平台编译与 build tag 隔离完整无误。
- **禁止通过修改 `.golangci.yml`（例如禁用规则、加排除项）来让自己写的代码过关**。代码不符合 lint 就改代码。
- 不要把 `omitempty` 顺手改成 `omitzero`（`.golangci.yml` 明确注释了：两者 JSON 序列化语义不同）。

### 3.6 Root TUN / Netfilter / Android DNS / 配置注入防回归自查清单（实机教训沉淀）

每当改动涉及 **`experimental/naraboxroot/`、`RuntimeTunInjector`、`VPNService`、DNS 劫持、路由规则注入或 UID/fwmark 过滤**时，必须逐条核对以下 6 类高发隐蔽坑，防止“单测全绿、真机悄悄泄漏/回环/黑洞”：

1. **Netfilter 钩子执行顺序与 `NF_INET_LOCAL_OUT` 出接口缓存陷阱（`mangle OUTPUT` → 重路由 → `nat OUTPUT` → `filter OUTPUT` → `mangle POSTROUTING`）**：
   - Linux `NF_INET_LOCAL_OUT` 仅在进入 `OUTPUT` 钩子前初始化一次 `nf_hook_state.out`（即预路由的物理网卡 `wlan0`）。即使 `mangle OUTPUT` 打标并调用 `ip6_route_me_harder()` 将 `skb_dst(skb)` 切至 `narabox` 或 `lo`，**后续 `filter OUTPUT` 看到的 `-o` 仍然是 `wlan0`**，而非重路由后的 `narabox`/`lo`！
   - **因此严禁**在 `filter OUTPUT`（`narabox-dns-v6blk`）按 `-o <tunIface>` 放行或对 `inputMark`（`0x400000`）/ `tproxyMark`（`0x800000`）执行 `REJECT`——这会导致全局 IPv6 UDP/TCP 53 被 100% 误杀。
   - **正确分层**：
     - `filter OUTPUT`（`narabox-dns-v6blk`）：双栈 `auto_redirect`（`linkLocalOnly`）模式下仅拦截 `! -o lo -d fe80::/10` 端口 53（先放行 `outputMark`/`resetMark` 与排除 UID），确保链路本地 RDNSS 毫秒级回退且不碰全局 IPv6；无可用 IPv6 DNS 时才全量阻断非 `lo` IPv6 端口 53。
     - `mangle POSTROUTING` 第 1 位（`narabox-dns-v6guard`，在高通 `qcom_qos_reset_POSTROUTING` 清标之前）：此时 `state->out` 才是真实的最终出接口；先放行 `-o lo`、`-o <tunIface>`、`ff00::/8`，再对仍携带 `inputMark` 或 `tproxyMark` 的端口 53 流量执行 `DROP`，彻底拦住因 `oif` 绑定（如 `SO_BINDTODEVICE`）重路由失败而试图逃逸到物理网卡的包。
     - **IPv4 存在完全同类的路径**（`iptables mangle POSTROUTING` 第 1 位 `narabox-dns-v4guard`）：`sing-tun` 对 UDP/53 做 `DNAT --to-destination <dns4>`（非 `auto_redirect` 则是 `narabox-dns-out`）后同样依赖 `ip_route_me_harder()`，绑定物理网卡的套接字会被内核 `fib4_rule_suppress` 压制 `table 2022` 结果而回落 `netd` 物理表（可用 `ip route get <dns4> oif wlan0 mark <inputMark>` 实证返回 `via <gw> dev wlan0`）。链内先放行 `-o lo`、`-o <tunIface>`，再仅对 `-m conntrack --ctstate DNAT` 的 53 端口包 `DROP`；**严禁按 `-d <dns4>` 匹配**（外部 `dns_address` 指向真实解析器时会黑洞核心自身与排除应用的直连查询）。TUN 接口名无法解析时必须跳过安装。TUN 接口名无法解析时必须跳过安装；新增的 `narabox-mss-out`（`mangle OUTPUT` 第 1 位）与 `narabox-mss-in`（`mangle PREROUTING` 第 1 位）只对 `-m owner --uid-owner 0` 的 SYN 打私有 connmark 位 `0x10000000/0x10000000` 并 `TCPMSS --set-mss <N>`（`--tcp-mss`，默认 1160，0 关闭），用于对抗路径 MTU 黑洞（实测约 1240B 丢弃 + `tcp_mtu_probing=0`），**严禁**放宽为全局 `--clamp-mss-to-pmtu` 或去掉 owner/connmark 作用域。
     - `filter OUTPUT`（`narabox-v6-blk`，仅当关闭 TUN IPv6 且开启“阻断非 DNS IPv6 流量”）：必须按 `icmpv6-type` 放行 NDP/MLD `130, 131, 132, 133, 134, 135, 136, 137, 143`（包含局域网全局单播 NA/NS）及链路本地 DHCPv6（UDP `546 -> 547`），其余非 `lo` ICMPv6 静默 `DROP`（禁止 `REJECT` 防止每分钟上百包的 ICMPv6 Type 1 回环风暴），TCP 用 `tcp-reset`、非 TCP 用 `icmp6-no-route`。
   - 修改策略路由或 DNS 规则前，先核验 `ip -6 route get fe80::1 oif wlan0 mark 0x400000`、`ip -6 route get 2001:4860:4860::8888 mark 0x400000`、`ip route get <dns4> oif wlan0 mark 0x400000`（预期回落 `dev wlan0`，即 IPv4 守卫要拦截的路径）与 `ip6tables -t mangle -nvL POSTROUTING`。
2. **Android `netd` Fwmark 语义与 `0x20000` 禁区**：
   - Android `netd` 给**全部系统 DNS 解析套接字**都会打上 `0x0F0068` 类似标记（含 `netId`、`explicitlySelected=0x10000`、**`protectedFromVpn=0x20000`**、`PERMISSION_NETWORK|SYSTEM`）。
   - `narabox-root` 运行在独立 Root TUN 进程而非 `VpnService` 下，**严禁**在任何 `narabox-dns-*` 链中加 `-m mark --mark 0x20000/0x20000 -j RETURN`（上游 `sing-tun` 在 Root TUN 下同样不豁免 `0x20000`）；核心自身出站统一通过 `outputMark` / `route.default_mark`（避开 `0xE31FFFFF`）与 `appUID` 豁免。
3. **Android UID 0（`netd`）耦合检查**：
   - 普通 App 的系统 DNS 均由 `netd`（UID 0）代发。任何把 UID 0 加入 `exclude_uid`（如用户勾选“绕过 Root”）或触发 `exemptUID0`（非 `auto_redirect` 且 `default_mark` 无效/撞保留位）的路径，都会让全机系统 DNS 劫持与 FakeIP 失效。UI 选项必须给出清晰风险说明，代码侧不得在存在有效 `default_mark` 时自动豁免 UID 0。
4. **`route.rules` 注入与 sing-box 1.15 `matchRule()` 语义核对**：
   - **无 `outbound` 的 `action: "bypass"` 在用户态 `matchRule()` 会被跳过**：上游 `route/route.go` 在 `action == bypass && outbound == ""` 时执行 `continue match`。凡是排在 `action: "sniff"` 之后的规则，TCP/UDP 流量进 TUN 嗅探后都会走 `matchRule()`，因此注入的 `action: "bypass"`（如 `ip_is_private`）**必须同时携带可用的纯 `direct` `outbound`**。
   - **插入位置必须在最后一个 `sniff` / `hijack-dns` / `protocol: dns` 之后**：不得只跳过数组开头连续的 `sniff`/`hijack-dns`（中间可能夹有 `port: 853 reject` 等规则），否则会把 `ip_is_private` 插到 `hijack-dns` 前面，误让 `192.168.1.1:53` / `172.19.0.2:53` 绕过劫持。
   - 检测已有规则时必须同时检查 `"invert": true`，避免把取反规则误判为已存在同类规则。
5. **跨层配置冲突检查（TUN 路由排除 / FakeIP / IPv6 开关）**：
   - 凡是自动向 `tun.route_exclude_address` 注入宽泛网段（如 `10.0.0.0/8`、`172.16.0.0/12`、`192.168.0.0/16`、`fc00::/7`、`fe80::/10`），必须核对是否与以下地址重叠：**TUN 自身网段**（`172.19.0.1/30`、`fdfe:dcba:9876::1/126`）、**外部 `dns_address`**、以及 **`dns.servers` 中的 `fakeip` 网段**（如旧配置常见的 `fc00::/18` 落在 `fc00::/7` 内）；`ROOT_TUN + auto_redirect` 改走规则级绕过，VPN / 非 `auto_redirect` 遇网段重叠时跳过冲突 CIDR 并回退规则级 `ip_is_private -> direct`（sing-box 在规则匹配前先完成 FakeIP 反查）。
   - 关闭 TUN IPv6（`ipv6Enabled == false`）时，必须同步剥离同时配有 `inet4_range` 的 `fakeip` 服务器的 `inet6_range`，防止核心经 IPv4 DNS 吐出不可进入 IPv4-only TUN 的 FakeIPv6 地址。
6. **真机 ADB 实测验证 SOP（接有测试机时改动 Root TUN / DNS 必做）**：
   - **查实际生效规则与包计数**（绝不只看规则文本，必须看 `pkts` 是否真的命中预期目标）：
     ```bash
     adb shell "su -c 'ip6tables -t filter -nvL narabox-dns-v6blk; ip6tables -t mangle -nvL narabox-dns-v6guard; ip6tables -t filter -nvL narabox-v6-blk 2>/dev/null; iptables -t nat -nvL sing-box-local-11; ip6tables -t mangle -nvL sing-box-local-6'"
     ```
   - **查系统解析器与真实 conntrack 标记**（确认 `netd` 实际命中的服务器、fwmark 与是否仍走 `fe80::1%wlan0`）：
     ```bash
     adb shell "su -c 'dumpsys dnsresolver | grep -A 30 \"NetId:\"; grep dport=53 /proc/net/nf_conntrack'"
     ```
   - **用非排除 UID（`adb shell` 默认 UID 2000）触发端到端系统解析与建连**，并对照 `root-stderr.log` 同时验证三件事：① 境外域名返回 FakeIP（`198.18.x.x` / `2001:2::x`）且日志出现 `inbound DNS packet` + `found fakeip domain` + `outbound connection to <domain>:443`（按域名拨号而非污染 IP）；② 国内域名走国内 DNS 返回真实 IP 且命中 `reverse_mapping`；③ `narabox-dns-v6blk` 中 `fe80::/10 REJECT` 计数增长而非 `RETURN` 计数增长。

---

## 4. 测试编写硬要求

本项目测试最大的约束是：**不能碰宿主机真实网络配置，不能要求运行测试的人是 root**。

1. **纯函数 + `isAndroid` 参数模式（首选）**：
   凡是涉及 Android 与 Linux 差异的解析逻辑，优先写成纯函数，签名形如 `xxxForOS(cfg ..., isAndroid bool)`，再由导出包装函数传入 `runtime.GOOS == "android"`。参考已有的 `parseRootDnsConfigForOS`、`defaultAutoRedirectMarksForOS`、`parseAutoRedirectMarkForOS`。这样能在普通 Linux 开发机上完整覆盖 Android 分支。
2. **包级变量 mock 与文件系统隔离**：
   现有代码用包级函数/超时变量（`netlinkRouteReplace`、`lchown`、`watchdogInterval`、`iptablesCleanupBudget` 等）做替换点。测试替换它们时：
   - 必须用 `t.Cleanup(func() { ... })` 恢复原函数/变量值，防止测试间污染；
   - **严禁调用 `t.Parallel()`**（包级变量和 `t.Setenv` 均非并发安全）；
   - 新增类似 mock 变量只允许在 `experimental/naraboxroot/` 内最小范围使用，不得在其他包效仿（其他包优先接口注入）。
   - **禁止在工作区残留临时文件（如 `cache.db`）**：任何在 Go 单测中启动 `daemon.StartedService` 或 sing-box 实例的用例，**必须**在 `ctx` 上注入 `filemanager.WithDefault(ctx, dir, dir, -1, -1)`（`dir := t.TempDir()`），防止 `cache.db` 写进仓库目录。
3. **不得触碰真实外部命令，但命令/脚本拼装必须可测**：
   单测中不得真的执行 `iptables`、`ip6tables` 或 `ndc`。Go 侧用临时目录假脚本 + `t.Setenv("PATH", ...)` 验证参数；Kotlin 侧拼装 root shell 脚本（如残留清理、启动命令、带 `starttime` 核验的停止与发信号脚本）应优先抽成纯函数（返回脚本文本）并在 JVM 单测中直接断言转义后的路径、变量展开、fallback 分支与正则，避免 shell 语法/转义缺陷漏测。
4. **高风险边界必测清单**：
   - **Go 核心**：正常路径、pre-cancel 保留旧状态、中途取消/超时回滚、IPv6 失败回滚 IPv4、无 `lastGoodConfig` 回滚清理、清理超时不置 `cleaned`/`initialCleanDone`、无激活链时跳过清理 fork、回滚保持 Doze 暂停态、禁用 DNS 劫持仍刷新 DNS 缓存、看门狗 Doze 退避与唤醒、双栈 TUN + 单栈 DNS 的 mark 掩码、Android 保留 fwmark（`0xE31FFFFF`）、非法 UID range（`start > end`）、符号链接拒绝（lock/PID/rules.tmp/chown）与暂存 socket 原子发布。
   - **Android 路由与 CIDR 清洗**：必须同时断言合法默认/半段/保留网段（`0.0.0.0/0`、`0.0.0.0/1`、`::/0`、`::/1`、`0.0.0.0/8`）不被误删，以及非法 loopback/主机未指定地址（`127.0.0.0/8`、`::1`、`0.0.0.0/32`、`::/128`）被过滤；验证 `NORMAL` 模式非 TUN 调参、`narabox-mixed-in` tag 去重与旧版 `stack: "gvisor"`/`"mixed"` 迁移；本地备份（`LocalBackupManagerTest`）须覆盖重复 ZIP entry 拒绝与越界 `scopeProfileIndex` 安全降级。
   - **Android 系统命令解析与生命周期脚本**：测试样例必须覆盖真实 AOSP 输出格式（如 `cmd package list packages --user all -U` 的单行逗号多 UID `uid:10123,1010123`）；覆盖单次 `su` 停服脚本的 `starttime` ticks 核验、`iptables-restore` 失败回退（无 `|| true` 吞错）与 `oomKillerEnabled` 开关透传。
   - **Android 覆写、合并与协程取消**：覆盖覆写删除 TUN 后的 VPN 兜底、空节点合并避免非法空 `selector`、`"proxy"` 选择器 tag 冲突与 `ntp.detour`/嵌套 dialer 重映射、`DeclarativePatcher` 的 `tag: null` 与缺失目标的 `_delete`/`_replace` 剥离、嵌套 JSON 键序去重、sing-box 1.15 对象形式参数化 `OutboundReference`、JS 脚本引擎超时/作用域隔离/**`CancellationException` 透传**与订阅头解析。
5. **测试命名与协程测试风格统一**：
   - Kotlin 单测统一采用反引号描述性命名（``fun `behavior under condition`()``），与 `RuntimeTunInjectorTest`、`ProfileMergerTest`、`RootPackageResolverTest` 保持一致，避免混用 camelCase 或 `method_underscore` 风格。
   - 涉及 `suspend` 逻辑的 Kotlin 单测优先使用 `kotlinx.coroutines.test.runTest`（已在 `testImplementation` 中声明）或确定性 fake，避免 `Thread.sleep` 制造脆弱时序；并且至少包含一条校验 `CancellationException` 未被吞掉的用例。

---

## 5. Android（`clients/android` 子模块）专项规范

1. **Kotlin 格式、导入、资源与静态检查**：
   - 遵守根目录 `.editorconfig`：4 空格缩进、最大行宽 140、允许尾随逗号、UTF-8、LF 换行；业务代码优先使用顶层 `import`，避免在函数体内散落全限定类名（如 `java.io.InputStream`、`android.app.Activity`；仅在发生同名冲突时例外，如 `android.provider.Settings` 与 `sfa.database.Settings`）。
   - 提交前跑 `./gradlew :app:spotlessApply :app:spotlessCheck` 修格式并验收，并人工清理改动文件里的未用 import、未用私有函数/参数（ktlint 1.x 与 detekt-formatting 的规则略有差异，勿遗留死代码）。
   - 遵守 Compose 习惯，不要随意关闭 `detekt.yml` 规则或往 `config/detekt/baseline.xml` 塞自己的新违规项。
   - **多语言字符串一致性**：凡在 `res/values/strings.xml` 新增或修改 NaraBox 定制文案，必须在 `res/values-zh-rCN/strings.xml` 同步增改，且占位符（`%s`/`%d`/`%1$s` 等）数量与类型必须完全一致。
2. **功能隔离原则（重点）**：
   - Root TUN 相关状态与启停逻辑收敛在 `bg/RootDaemonController.kt`、`bg/RootTunService.kt`；覆写逻辑收敛在 `override/` 包内。
   - **不得改变上游 VPN（`VPNService`）与普通 NORMAL 模式的既有行为**（除非任务明确要求修这两者的 bug）。修改公共设置项或 Service 入口时，必须检查非 Root 路径的分支是否原样保留。
   - **VPN / NORMAL 默认直通规则（硬性）**：`BoxService` 中 `overrideOptions()` 必须保留上游原生实现（把 `Settings.autoRedirect` 与按应用包列表交给 libbox Go 侧 `daemon/instance.go` 处理），不得再返回 `OverrideOptions(false, emptyList(), emptyList())` 清空上游配置。默认无自定义覆写、无显式调参（或开启 `disableAllOverrides`）且 **配置已含 `tun` 入站**时，`compileForVpnOrNormal` 必须原样返回 `rawContent` 字节，不做 JSON 往返。
   - **显式运行模式与覆写后 TUN 兜底契约**：`Settings.detectServiceMode()` 必须尊重显式 `runMode`（`ROOT_TUN`→Root、`NORMAL`→Normal、`VPN`→VPN），**禁止**再退回上游“按 `hasTunInbound(原文件)` 自动降级为 NORMAL ProxyService”的旧逻辑。只要 `runMode == VPN` 且进入了 `ConfigCompiler.compile()`（无论是原始配置缺 TUN，还是启用了自定义覆写/调参），一律传 `ensureTunInbound = true`，确保覆写删除 `tun` 后仍能在编译尾段补回默认 TUN 入站。
   - **CIDR 清洗按字段区分（源于 `0.0.0.0/0` 与 `0.0.0.0/1` 被误删审查）**：`RuntimeTunInjector` 过滤非法前缀时必须区分接口/DNS 地址（`address`/`dns_address` 禁止任意前缀的 `0.0.0.0`/`::` 与 loopback）与路由前缀（`route_address` 保留 `0.0.0.0/0..31` 与 `::/0..127`；`route_exclude_address` 保留 `0.0.0.0/8` 等合法网段，仅剔除 loopback、`0.0.0.0/0`、`::/0`、`/32`、`/128`）。
   - **ROOT_TUN 字段清理完整与上游 1.15 对齐**：
     - `RuntimeTunInjector` 在 `runMode == ServiceMode.VPN` 下禁止删除用户配置里的 `include_uid`/`exclude_interface` 等 TUN 字段；在 `ROOT_TUN` 下启用 `perAppEnabled` 时必须同时清除 profile 残留的 `include_uid_range`/`exclude_uid_range`/`include_android_user`。
     - `ROOT_TUN` 启用 `auto_redirect` 时，除删除 `route.default_mark` 外，必须清理**全部包含 `DialerOptions` / 内联 `HTTPClientOptions` 的配置段**（`outbounds` 含 `http_client` 与 `realm.http_client`、`endpoints`、`dns.servers`、`http_clients`、`certificate_providers[].http_client`、`route.rule_set[].http_client`、`services` 含 `mesh_with`/`verify_client_url`/`dashboard.http_client`/`tls`（含 `acme(.http_client)`、内联 `certificate_provider(.http_client)`、`reality.handshake`）、`ntp`、`inbounds` 含 `control_dialer`/`tunnel_dialer`/`http_client`/`realm.http_client`/`tls`（同上）/`handshake`/`handshake_for_server_name` 及 `tailcat` 顶层）中的 `routing_mark`，对齐上游 `common/dialer/default.go` 的冲突校验；`route.rule_set[].tag` 解析须兼容 1.15 数组形式多 tag；`applyRootBypassDirect` 仅转换纯 `direct` 出站（避开含 `detour`/`bind_interface` 等自定义字段的 `direct`）且排除携带 `override_address`/`tls_fragment`/`tls_spoof` 等 `RawRouteOptionsActionOptions` 修饰键的规则；`sharedInterfaces`/`bypassRuleSetTags` 必须与已有数组合并而非覆写；全局注入 `tcp_fast_open` 时必须跳过 `anytls`（`protocol/anytls/outbound.go` 拒绝 TFO）与已配置 `network_strategy`/`network_type` 的出站；禁用 TCP Keep-Alive 时须同步移除 `openconnect` 的 `tcp_keep_alive_enabled`。
     - `ProfileMerger` 等处理出站引用的逻辑须同时兼容 sing-box `v1.15.0-beta.7+` 的字符串与对象形式参数化 `OutboundReference`（含 `selector.default`、`outbounds`、`detour`、`download_detour`、`external_ui_download_detour`、`certificate_providers[].http_client`、`services[].dashboard.http_client`/`tls` 与 `inbounds[].tls` 中的 `acme`/`certificate_provider`/`reality.handshake`、`outbounds[].realm.http_client` 及内联 `http_client` / `inbounds` 拨号器，但不得误改非 `tailcat` `ListenOptions.detour` 的入站引用，副配置节点的 `http_client.detour`/`realm.http_client.detour` 须保留对应自定义内置出站并按副配置自身 `profileTagMap` 重映射、防回退至 `block` 或自环 `detour`，且副配置内置出站不得污染主配置分组判定用的 `baseBuiltInTags`）。
     - VPN 下使用 `Settings.perAppProxyList` 时必须先 `substringBefore('#')` 去掉 ROOT_TUN 多用户后缀；`RootPackageResolver` 解析 `cmd package list packages --user all -U` 时必须按逗号拆分多 UID（`uid:10123,1010123`），且 UI 需兼容仅存在于工作空间/副用户的包与同 UID 多包名。
   - **订阅更新与远程下载规则**：`HTTPClient.getWithHeaders` 在 `useProxy == false`（默认）时必须使用 libbox 原生 HTTP 客户端（与上游 `getString` 同栈，不暴露响应头）；`HttpURLConnection` 仅允许用于用户显式开启的 `useProxy == true` 本地代理路径（VPN 模式下优先读取 `VPNService.activeHttpProxy`，`ROOT_TUN` 模式按需自动注入本地回环 `mixed` 入站以支撑代理更新）。两条路径均须校验初始 URL 合法性（`validateInitialUrl`）与 UTF-8 响应体 `maxBytes` 上限；远程订阅校验优先走 `checkConfig()` 快路径，失败时通过 `RuntimeConfigHelper.validateRemoteProfileContent()` 回退 `ConfigCompiler` 编译校验（兼容 YAML/JSONC/旧版 `stack` 与覆写）；远程覆写导入/刷新/定时自动更新（`OverrideItem.autoUpdate` + `updateViaProxy`）统一走 `validateRemoteOverrideBody` 校验非空、上限与非 HTML 错误页。
   - **libsu `Shell` 调用铁律（源于线上崩溃教训）**：libsu 一旦创建过主 Shell，再调用 `Shell.setDefaultBuilder` 会抛 `IllegalStateException("The main shell was already created")`，若发生在 Kotlin `object` 的 `init`（`<clinit>`）中会导致整个 App 以 `ExceptionInInitializerError` 闪退且该类永久不可用。
     - **禁止**在 `bg/` 任何文件里直接写 `Shell.cmd(...)` 或调用 `Shell.setDefaultBuilder(...)`；统一走 `bg/LibsuConfig.kt`（`LibsuConfig.job(...).exec()` 或先 `LibsuConfig.ensure()`）。
     - 只有 `LibsuConfig.kt` 和上游 `RootClient.kt`（`init` 委托 `LibsuConfig.ensure()`）允许触碰 `Shell.setDefaultBuilder` 相关配置。
     - 在主线程 `Handler`/Compose `scope.launch` 中执行 Root 权限检查或切换模式时，必须包 `try/catch`、防重入状态锁（`isSwitchingMode`）和超时兜底，禁止并发切换或未捕获异常冒泡到主线程。
   - **Kotlin 拼装 Root Shell 脚本铁律（源于 `.tmp` 错展开、`|| true` 吞回退、libsu 顶层 `exit` 杀常驻 Shell、PID 复用误杀与 `sing-box-*` 链漏删审查）**：
     - Kotlin 变量一律在 Kotlin 侧拼完路径与后缀后再 `shellQuote(...)` 嵌入脚本，**严禁**写 `${'$'}{kotlinVar}.tmp` 这类把 Kotlin 变量误当 shell 变量的模板。
     - **严禁在提交给 `LibsuConfig.job(...)` 的脚本顶层执行 `exit`**：libsu 会在脚本尾部追加 `__RET=$?; echo <END_UUID>`，顶层 `exit` 会直接杀死常驻 `su` Shell 导致 EOF 与假失败；凡需提前返回退出码的脚本必须包在 POSIX 子 shell `( ... )` 内，并用最后一条命令/子 shell 透传退出码。
     - **严禁在依赖退出码触发回退分支的命令后加 `|| true`，残留清理脚本须纯 POSIX `sh`（禁止依赖 `awk`）并透传真实 `clean_rc` 退出码**：例如 `iptables-restore --noflush -w 2` 失败时必须进入逐条删除回退分支，且残留清理脚本尾部 `ndc ... || true` 不得覆盖前面的清理失败码（以免误删 `root-tun.shared-dirty`）。
     - **阻塞 JNI gRPC 调用必须挂接取消断开**：在 `withTimeout` / `withTimeoutOrNull` 内调用阻塞式 `CommandClient`（如 `serviceReload`、`getStartedAt`）时，必须经 `suspendCancellableCoroutine` 并在 `invokeOnCancellation` 中调用 `client.disconnect()` 解除阻塞线程。
     - **PID 复用防护与单次 Shell 批处理**：对 Root daemon 发送信号（`SIGUSR1`/`SIGUSR2`/`SIGTERM`/`SIGKILL`）或等待退出前，必须核验 `/proc/<pid>/stat` 非僵尸（`$1 != "Z"`）且启动时间戳 ticks（`${20}`）匹配；停止+等待+强杀应合并进单次 `su` 脚本（`buildStopAndWaitScript`），禁止在 Kotlin 侧用 100ms 循环反复拉起上百次 `su` 进程。
     - **状态文件不变量**：严禁写入不可解析或占位性质的 `"pid:0"` 状态文件，避免破坏 `startTimeTicks > 0` 的校验契约。
     - 清理上游 `sing-tun` iptables 链时，跳转匹配正则必须覆盖 `sing-box` 与 `sing-box-*`（如 `/-j sing-box(-[A-Za-z0-9_.-]+)?( |$)/`），且必须两阶段执行（先全部 `-F` 清空跨链引用，再全部 `-X` 删除）。
   - **协程取消、作用域与原子写入铁律（源于超时语义反转、切页半写与文件截断审查）**：
     - **严禁吞掉 `CancellationException`**：在 `suspend` 函数内部或 `withTimeoutOrNull(...)` 块内，禁止使用 `runCatching { ... }` 或不区分类型的 `catch (e: Exception)` 吞掉 `CancellationException` / `TimeoutCancellationException`（否则会破坏结构化并发，甚至把超时探测误判为“服务已停”）。必须显式 `catch (e: CancellationException) { throw e }`，仅在有意转换超时语义时显式捕获 `TimeoutCancellationException`。
     - **持久化/切模式副作用禁止挂在页面 `rememberCoroutineScope()`**：切换运行模式、写入 `/data/adb` 开机脚本、保存脚本选项、合并配置文件等不可中断的副作用，必须运行在 Application 生命周期的 `ServiceTransitions.scope` 中，防止用户退出页面或关闭弹窗把操作砍在半途。
     - **原子文件写入**：所有 profile、覆写片段、运行时配置（`runtime-root.json`）与状态文件的写入统一使用 `File.writeTextAtomically(...)`（`ktx/Files.kt`，先 `flush()` + `fd.sync()` 再 `renameTo`），禁止直接 `File.writeText(...)` 导致崩溃截断。
   - **Root TUN 与 VPN Service 隔离、并发与生命周期铁律**：
     - **控制 socket 绝不共用**：libbox `CommandServer`（`commandServerListenPort=0`）监听在 `<filesDir>/command.sock`；`narabox-root` 的 `--base-dir` 必须固定为独立子目录 `<filesDir>/root-tun`（通过 `RootDaemonController.rootBaseDir()`），**严禁**改回 `filesDir` 或在清理脚本中删除 `<filesDir>/command.sock`。
     - **单例控制器串行化与代际防误杀**：`RootDaemonController` 的 `start`/`stop`/`probeRunning`/`reload` 必须通过 `operationMutex` 串行化，并维护递增 `launchGeneration`；任何异步/后台停服（如 `RootTunService.onDestroy` 独立线程）必须携带 `expectedGeneration`，防止滞后清理误杀新启动的守护进程。
     - **`setupLibbox` 锁内零 `su` 原则**：`Application.setupLibbox()` 持有 `setupAccess` 锁期间禁止发起同步 `su` shell；冷启动在 `setupCompleted = true` 前于锁内仅执行零 `su` 的 `LocalSocket` 探活同步 Root socket 路径，防止并发调用拨错控制面。
     - **探活 socket 不得串线**：`ServiceTransitions.awaitLibboxStopped` 在探测 libbox 控制面之前必须先调用 `RootDaemonController.clearCommandSocketPathOverride()`，确保探测的是 `<filesDir>/command.sock` 而非残留的 `root-tun/command.sock`。
     - **绑定 Service 复用复位与冷启动初始化**：`RootTunService` 在 `onStartCommand()` 必须立即复位 `stoppedIntentionally = false`、标记 `startedBySelf` 并始终履行前台通知契约（含 `Stopping` 窗口期），同时在 `onStartCommand()` 与 `onBind()` 恢复协程最前面显式执行 `Settings.dataStore.initialize()` 与 `Application.application.setupLibbox()`（覆盖开机脚本冷启动与进程被杀后冷恢复）；仅绑定未启动的实例在 `onDestroy()` 时不得误触停服清理。
     - **清理边界**：状态探测（`probeRunning()`）须通过 `resolveTargetDaemon()` 识别活进程（防 `stateFile` 缺失误拆活进程），发现死残留时只清理 `narabox-*` 自有链（`includeSharedSingTun = false`）并持久化 `root-tun.shared-dirty` 标记（纳入 `hasLeftoverState()`），待后续 `stopInternal()`/`ServiceTransitions` 完成共享 `sing-box`/`table 2022`/`pref 1` 清理成功后再删除。
     - **模式切换必须串行且等待完成**：切换 VPN/Normal/Root TUN 或重启服务时，统一走 `bg/ServiceTransitions.kt`（`prepareForSwitch` / `prepareNonRootStart` / `awaitStoppingFinished` / 全局 `isSwitchingMode` 防重入，内部同时等待 `RootTunService.awaitStopped()` 与 `BoxService.awaitStopped()` 再兜底停 daemon 与探测 socket；切往 VPN 需授权时经 `GlobalEventBus.tryEmit(UiEvent.RequestStartService)` 交由 Activity 级 `prepareLauncher` 处理，禁止使用会随页面销毁注销的屏幕级 launcher）。非 Root 启动路径先做纯文件检查 `hasLeftoverState()`，避免给无 Root 用户弹 `su` 授权框。
     - **参数隔离与快速直通一致性**：Root 专属参数（`tunAutoRedirect`、`tunRootBypassDirect`、`tunOverrideAndroidVpn`、`tunSharedInterfaces`、`tunBypassRuleSetTags`）只允许在 `RootTunService` 和 `RuntimeTunInjector` 的 `ROOT_TUN` 分支生效；`NORMAL` 模式下若用户显式调整了 DNS/Route（含 `networkStrategy`）/Dialer 参数须正常应用而不注入 TUN，且 `hasNonDefaultTuning()` 忽略纯 TUN 项；`BoxService` 直通快路径必须检测并迁移旧版 `stack: "gvisor"`/`"mixed"`；`PerAppProxyScreen` 在 root 包列表查询失败时仍须保留已选的 `#userId` 多用户条目，扫描应用按 `spec` 建键防双开覆盖。
     - **通知与后台低开销**：`ServiceNotification` 仅在亮屏启动时开启状态流并缓存格式化网速文本，禁止在无变化时重复执行 Binder `notify()`，并在 `notificationBuilderLock` 内统一协调 `closed`、`receiverRegistered`、`commandClient.connect()`/`disconnect()` 与 `notify()`/`cancel()`，防止退服后残余常驻通知或泄漏 1 Hz 状态流。
   - **Compose 并发、保存状态、低频重组与数据库并发铁律**：Compose `SnapshotStateMap` / 列表状态项不得直接传入 `Dispatchers.IO` 协程遍历或原地修改；必须在主线程做不可变快照（如 `optionValues.toMap()` 或构造新 `OverrideItem` 副本）后再切后台线程持久化；`OverrideManager` 全部写入（`create`/`update`/`move`/`delete`）必须经 `mutationMutex` 串行化并在写盘前确认记录存在，删除 Profile 时必须级联清理对应局部覆写；异步更新 `OverrideItem`（含 `EditOverrideScreen.saveOverride`）前须通过 `OverrideManager.get(id)` 读取最新行再拷贝目标字段防并发覆盖或复活已删除项；**严禁将大型编辑正文（如最高 2 MB 的覆写脚本）存入 `rememberSaveable`（Binder `Bundle`）或在每次击键时全量拷贝正文**，应放入 `ViewModel` 并在 `onDispose` 拍取快照；**严禁将 1 Hz 实时遥测（内存/协程/实时网速/连接数）合入顶层 `DashboardUiState`**，须隔离到 `@Immutable` 独立 `StateFlow` 仅在叶子卡片与 `LiveStatusBarOverlay` 收集，`LineChart` 等自定义绘制必须复用 `Path`/`DashPathEffect` 避免每帧堆分配；`CommandClient.disconnect()` 须清空缓存防断连后派发旧值；`LocalBackupManager` `REPLACE` 恢复后须调用 `MainActivity.reconnect()` 对齐新 `serviceMode` 绑定。
   - **界面布局与文案对齐上游 SFA Material 3 规范**：
     - 设置页结构严格沿用上游 `SettingsScreen` / `CoreSettingsScreen` / `AppSettingsScreen` 约定：分区标题用 `labelLarge` + `primary` + `padding(horizontal = 32.dp, vertical = 8.dp)`；分组卡片用 `Card(surfaceContainer)`；列表项使用 `Icons.Outlined.*`（`primary` 着色）、`bodyLarge` 标题与 `bodyMedium` `onSurfaceVariant` 说明，禁用态统一 `0.38f` 透明度；卡片首/尾/单项必须按 `RoundedCornerShape(12.dp)` 裁剪水波纹，开关项支持整行点击；单选弹窗采用 `selectableGroup()` + `RoundedCornerShape(8.dp)` 行裁剪。
     - 保持信息层级克制：将高频核心开关与低频高级参数分离（高级参数放可折叠区块并展示“已自定义 N 项”），不把跨模式项（如日志级别、网络调优）塞进仅 TUN 分组。
     - 中英文术语统一：中文统一使用“泄漏”（非“泄露”）、“VPN 服务”/“Root TUN”/“仅代理”、“本地回环代理”，面向用户的说明文案避免暴露 `auto_redirect`、`FD` 等内部代码标识符。
3. **配置覆写与合并安全**：
   - 跑 QuickJS 脚本必须保留超时限制（QuickJS native evaluation timeout），防止用户脚本死循环把主进程卡死。
   - `RuntimeTunInjector` 的保底注入逻辑不能被“关闭覆写开关”跳过（见 commit `7d3b2e0`）：Root TUN 要正常工作，TUN inbound 和 DNS 路由注入必须始终生效；注入 `narabox-mixed-in` 等辅助入站时必须先做 tag 去重。
   - `DeclarativePatcher` 判定 tag 键合并时必须检查 `(it["tag"] as? JsonPrimitive)?.contentOrNull != null`（不能用 `!= null` 误把 `JsonNull` 当成有效 tag），并在目标 key 缺失时同样剥离 `_delete`/`_replace` 元字段。
   - `ProfileMerger` 合并时必须避免默认 `"proxy"` 选择器与原始节点 tag 碰撞，且须重映射全部引用位点（含 `ntp.detour`、endpoint/service 嵌套 dialer 及 1.15 对象形式 `OutboundReference`）。
   - 任何覆写/合并操作不得直接 mutate 传入的原始 profile 对象（先拷贝再改），写入失败要回滚数据库/文件状态。
4. **原生二进制、构建标签与包体积纪律**：
   - 不要打开 `abiFilters` 加 `arm64-v8a` 以外的 ABI，因为 `libboxcore.so` 与 AAR 目前只构建 `arm64-v8a`。真有多 ABI 需求，必须同步改 `scripts/build_core.sh` 并先向用户确认包体积代价。
   - `scripts/build_core.sh` 通过 `sing-ffi` 构建共享核心 `libbox.aar`/`libbox-legacy.aar`（`ffi.json` 保持与上游相同的 `build.tags`，不再额外加 `with_gvisor`），并用 NDK 将 `scripts/narabox_launcher.c` 编译为 ~5.8 KB 的 `libboxcore.so`；`app/build.gradle.kts` 的 `release` 构建启用 `isShrinkResources = true` 与重复 `META-INF` 排除。改动 `useLegacyPackaging` 前必须确认 `nativeLibraryDir` 提取契约仍被满足。
5. **子模块两层提交（顺序严格）**：
   - 第一步：进入 `clients/android`，`git add` + `git commit`（message 规范见第 7 节），如任务要求推送则先推送子模块。
   - 第二步：回到主仓库根目录，确认 `git status` 中 `clients/android` 显示为新 commit 指针，执行 `git add clients/android` 并在父仓单独提交一次（`chore(android): update clients/android submodule ...` 或对应的 `fix(...)`/`feat(...)`）。
   - **禁止**只在子模块工作区留下未 commit 的改动却在父仓提交；**禁止**父仓引用的子模块 commit 是你本地没 push 且用户不知道的悬空 commit（交付说明里要注明子模块是否已 push）。

---

## 6. 本地验证门禁（因为暂不改 CI，这就是唯一的门禁）

任何任务交付前，**必须实际执行**以下与你改动范围对应的命令，不许“理论上应该能过”。

### 6.1 Go 核心改动必跑（在仓库根目录）

```bash
# 1. 格式检查（输出必须为空；非空则执行 gofumpt -w 或 golangci-lint fmt 修正）
gofmt -l cmd/sing-box experimental/naraboxroot experimental/libbox/command_socket_*.go experimental/libbox/narabox_root_android.go experimental/libbox/memory_narabox_*.go experimental/libbox/narabox_helpers.go route option

# 2. 上游零触碰门禁（输出必须为 0）
git diff v1.15.0-beta.8 -- option/ route/ daemon/ protocol/ .github/ | wc -l

# 3. 无 tag 编译（上游 CI 必测项，漏 import/build tag 在这里暴露；输出到 /dev/null 避免在工作区残留二进制）
go build -o /dev/null ./cmd/sing-box

# 4. 带默认 tags + LDFLAGS 编译
go build -tags "$(cat release/DEFAULT_BUILD_TAGS_OTHERS)" \
  -ldflags "$(cat release/LDFLAGS)" \
  -o /dev/null ./cmd/sing-box

# 5. 相关包单元测试（加 -count=1 避免命中缓存；若涉及 linkname 未定义符号报错，在 go test 上加 -ldflags "-checklinkname=0"）
go test -race -count=1 ./experimental/naraboxroot/ ./cmd/sing-box/ ./route/...
go test -count=1 -ldflags "-checklinkname=0" ./experimental/libbox/

# 6. 多平台交叉编译检查（narabox-root 跑在 Android，核心仓须守住非 Linux 编译）
CGO_ENABLED=0 GOOS=android GOARCH=arm64 go build \
  -tags "with_quic,with_wireguard,with_utls,with_clash_api,with_openvpn,with_openconnect,with_ikev2,with_sstp,with_usbip,with_tailscale,badlinkname,tfogo_checklinkname0" \
  -ldflags "-X runtime.godebugDefault=multipathtcp=0,tlssha1=1 -checklinkname=0" \
  -o /dev/null ./cmd/sing-box
CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -o /dev/null ./cmd/sing-box
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -o /dev/null ./cmd/sing-box

# 7. 可选但强烈推荐：lint（若本机安装了 golangci-lint）
golangci-lint run ./experimental/naraboxroot/... ./cmd/sing-box/... ./route/...
```

> 已实测确认：上述第 2~5 条命令在当前开发环境可直接通过。统一用 `-o /dev/null` 是为了避免在工作区留下 `./sing-box` 或 `/tmp` 临时二进制（某些沙箱环境对 `rm` 有额外拦截）。

### 6.2 Android Kotlin 改动必跑（在 `clients/android` 目录）

```bash
# 编译、定制单测与 Debug 打包
./gradlew :app:compileOtherDebugKotlin :app:testOtherDebugUnitTest :app:assembleOtherDebug \
  -Dorg.gradle.jvmargs="-Xmx3072m -XX:MaxMetaspaceSize=1024m" --max-workers=2

# 格式检查（先对本次改动跑 spotlessApply，再跑 spotlessCheck）
./gradlew :app:spotlessApply :app:spotlessCheck
```

- **R8 阶段 "Gradle build daemon disappeared unexpectedly" 的真实原因**：`gradle.properties` 默认 `org.gradle.jvmargs=-Xmx8192m`，而宿主若只有 7～8 GiB 内存且运行着 `earlyoom`，`assembleOtherRelease` 的 R8 会在堆增长时被 earlyoom 直接杀掉（daemon 无 Java 异常、无 `BUILD FAILED` 行，管道末尾 `| tail` 还会把退出码掩盖成 0）。此时不要改仓库配置，改用 `./gradlew :app:assembleOtherRelease --no-daemon --max-workers=1 -Dorg.gradle.jvmargs="-Xmx2800m -XX:MaxMetaspaceSize=700m -Dfile.encoding=UTF-8"`，并且**务必通过 `> log 2>&1; echo $?` 捕获真实退出码并核对 APK 时间戳**，不要信任 `gradlew ... | grep | tail` 的退出码。

- **关于 `detekt` 的真实基线（防止 AI 谎报或作弊）**：当前仓库未包含 `config/detekt/baseline.xml`，直接跑 `detekt` 在干净的上游 HEAD 上就会报约 2500+ 条历史告警（包含大量上游未改动文件的 `MagicNumber`/`NoUnusedImports` 等）。因此：
  - **禁止**为了“让 detekt 过”而临时生成/塞入 `baseline.xml`、修改 `detekt.yml` 关闭规则，或往文件头加 `@Suppress` 掩盖自己新写的烂代码。
  - 你的硬性要求是：`spotlessCheck`、`testOtherDebugUnitTest` 必须通过；若额外跑了 `detekt`，只能把它当作参考对比，如实报告历史基线失败，并自查本次新增代码没有引入严重规则问题。
- 如果因为本机缺 Android SDK / NDK / JDK 21 等**纯环境原因**导致命令无法运行：如实写出哪条命令没跑成、具体报错是什么，并建议用户在有环境的机器执行。**严禁编造“测试已通过”或伪造输出。**

### 6.3 交付汇报格式（固定包含以下四项）

1. **改了什么**：列出主仓与子模块分别改动的文件及一句话原因。
2. **本地验证结果**：逐条列出实际跑过的命令和结果（通过/失败），未跑的命令单独说明原因。
3. **上游分叉影响**：如果本次改动了 `option/`、`route/`、`protocol/`、`experimental/libbox/` 等上游文件，必须显式提醒：“本次触碰了上游文件 X，未来合并上游新版本时需注意冲突/语义兼容”。
4. **子模块状态**：说明 `clients/android` 是否已单独 commit、是否已 push、父仓 gitlink 是否已同步更新。

---

## 7. Commit Message 规范

沿用现有 Git 历史的 Conventional Commits 风格，**英文撰写**，首行不超过 72~100 字符，不加结尾句号：

```text
<type>(<scope>): <imperative summary>
```

- 常用 `type`：`feat`、`fix`、`chore`、`refactor`、`perf`、`test`、`docs`。
- 本 fork 推荐使用的 `scope`：
  - 主仓 Root TUN 改动：`narabox-root`，例如 `fix(narabox-root): close dns hijack chains before core reload`
  - Android 定制功能：`android` 或 `narabox`（与已有历史保持一致），例如 `fix(android): ...`（子模块内部常用 `fix(narabox): ...`，沿用所在仓库就近历史即可）
  - 子模块指针更新：父仓使用 `chore(android): update clients/android submodule ...` 或伴随对应功能提交
  - 纯文档：`docs(narabox): add ...`
- 单个 commit 聚焦一件事，不要把格式化全仓代码、升级依赖、改功能混在一个 commit 里。

---

## 8. 跟随上游升级的特别规矩

如果用户要求“把上游新版本合进来”（例如从 `v1.15.0-beta.8` 升到下一个 beta）：

1. **先建备份分支或 tag**，命名沿用仓库已有习惯 `backup/pre-<版本标识>-<短hash>`（仓库里已有 `backup/pre-beta5-7430b988` 先例）。
2. 合并前检查子模块：Android 上游分支与 fork 分支也要先在 `clients/android` 内处理，不要在父仓用 `git submodule update --remote` 盲目把 Android 子模块指回上游官方仓库。
3. 冲突解决时必须保住的核心定制点（对照第 1 节表格）：
   - `option/` 与 `route/` 一律直接采用上游版本（保持零 diff），`experimental/naraboxroot/` 与 `cmd/sing-box/cmd_narabox_root.go` 为 Fork 自有文件独立演进。
   - `experimental/libbox/ffi.json` 仅保留 `"${NDK_VERSION}"` 变量（`build.tags` 与上游完全一致）。
   - `experimental/libbox/narabox_root_android.go`、`memory_narabox_*.go`、`narabox_helpers.go`、`command_socket_override.go`（Fork 自有）与 `command_socket_unix.go` 的 `SetCommandSocketPath` 补丁（上游修改点）；合并时保留 override 分支，并确认 Android 侧成对恢复默认路径的调用链完整。
4. 合并后同步更新版本号（如有硬编码默认值）：
   - `clients/android/scripts/build_core.sh` 中 `VERSION="${VERSION:-...}"` 的默认版本；
   - `clients/android/version.properties` 中的 `VERSION_NAME`（上游一般自带更新，确认即可）。
5. **上游强推重写历史时的假冲突处理（beta.7→beta.8 实战教训）**：SagerNet 的 `dev`/`testing` 会在 beta 之间被 force-push 重写，`git merge-base` 会退回到很旧的共同祖先（如 `1.14.12`），导致 git 把 fork 早已吸收的上游改动当成“新改动”，产生几十个**假冲突**（子模块 27 个、父仓 43 个，真实语义冲突仅各 2～3 个）。正确做法：
   - 父仓：先 `git diff --name-only v<旧tag> HEAD` 列出 fork 真正触碰的文件；冲突文件中凡不在该清单内的上游文件一律取上游版本（`git checkout v<新tag> -- <file>`），仅手工合并 fork 定制点（`ffi.json` 仅保留 `${NDK_VERSION}`、`command_socket_unix.go` 保留 `commandSocketPath()` 补丁、`clients/android` gitlink 指向子模块合并结果）；合并后必须用 `git diff --cached --name-status v<新tag>` 过滤掉 fork 自有路径后**输出为空**，并逐目录核对 `option/ route/ daemon/ protocol/ .github/` 零 diff（注意方向：曾被误删的 `adapter/outbound.go` 这类“上游仍存在”的文件要从新 tag `git checkout` 回来，而上游已删除的文件如 `experimental/libbox/overlay/*` 要删掉）。
   - 子模块：旧的上游尖端提交（force-push 前的 `Bump version` 提交）仍在本地对象库，以它为**真实合并基**逐文件 `git merge-file -p <ours> <base=旧尖端:file> <theirs=新尖端:file>` 重做三方合并，假冲突自动消失；合并提交后 `git diff --cached HEAD~1 --stat` 应恰好等于上游真实增量（本次 14 个文件）。
   - 合并后核查 `go list -m -f '{{.Dir}}' github.com/sagernet/sing-tun` 新旧版本的 `redirect.go`/`redirect_linux.go`/`tun.go`/`tun_rules.go` 是否逐字节一致（`naraboxroot` 的 mark/掩码/`ExcludedRanges` 镜像依赖它们），并 `git diff v<旧tag> v<新tag> -- option/` 确认 schema 是否需要同步到 `RuntimeTunInjector`/`ProfileMerger`。
6. 跑完第 6 节全部本地验证，确认无误后再交付，不得跳过。

---

最后提醒：本项目的魅力在于**紧贴上游、改动极小**。任何让你“顺手大改上游架构”“为了省事加一堆全局开关”“把 CI 文件改了”的念头，都请先停住，优先用最小、最隔离、可测试的方案实现需求。
