# NaraBox Fork — AI Agent 开发规范（严格版）

> **适用对象**：所有在本仓库（含 `clients/android` 子模块）执行代码编写、修改、重构、修复、升级依赖、提交等操作的 AI Agent / 编码助手。
>
> **效力**：本文件中的「红线规则」优先级高于你自身的通用编码习惯、上游教程或“顺手优化”的冲动。违反红线视为任务失败，必须回滚违规改动。
>
> **文件命名说明**：上游 `.gitignore` 明确忽略了根目录的 `AGENTS.md` 与 `CLAUDE.md`。为确保本规范能被 Git 跟踪、随仓库分发，统一存放在 `docs/narabox/AI_AGENT_GUIDE.md`。如果用户本地另有 `AGENTS.md` / `CLAUDE.md`，其中的要求不得与本文件的**安全与 CI 红线**冲突。

---

## 0. 第一红线：暂不做 CI 更改（必读）

**【当前阶段明确标注：本 Fork 暂不做 CI 更改】**

上游继承来的 `.github/workflows/`（如 `lint.yml`、`test.yml`、`build.yml`）只在 `oldstable / stable / testing / unstable` 等分支 push 时触发，本 fork 的日常开发分支（`feat/android-1.15.0-beta.6` 等）不会自动触发 CI。**这是当前已知的、被人为接受的现状，不是让你去修的 Bug。**

未经用户在当前任务中**明确、单独地口头/文字授权**，你**绝对禁止**：

1. 新增、修改、重命名、删除 `.github/**` 下任何文件（包括 `workflows/*.yml`、`ISSUE_TEMPLATE/*`、actions 配置）。
2. 修改 `.github/workflows/lint.yml` 或 `test.yml` 中的 `branches:` 触发条件，试图“修好 fork 分支不跑 CI”的问题。
3. 修改 `Makefile` 中的 CI 专用目标（如 `ci_build`）或 `release/` 下供 CI 调用的构建脚本逻辑以适配 CI 行为。
4. 新建其他 CI 配置（如 `.gitlab-ci.yml`、`azure-pipelines.yml`、Jenkinsfile 等）。
5. 以“跑一下 GitHub Actions 验证”为由执行 `git push` 或触发远端 workflow。

**正确做法**：放弃“靠 CI 兜底”的想法，把所有验证放在**本地**完成（见第 6 节），并在最终回复中如实汇报本地命令的执行结果。若发现只有 CI 才能复现的问题，**报告给用户并停止**，不要顺手改 workflow。

---

## 1. 先认清边界：哪些是上游代码，哪些是 Fork 定制

动手前必须先确认改动落在哪一层。本 fork 的核心定制清单（`git diff v1.15.0-beta.6..HEAD`）目前仅包含：

| 文件/目录 | 性质 | 修改约束 |
| --- | --- | --- |
| `cmd/sing-box/cmd_narabox_root.go` | Fork 自有（薄 cobra 入口，委托 `experimental/naraboxroot.Run`） | 仅负责 CLI flag 解析与转发 |
| `experimental/naraboxroot/` | Fork 自有共享包（`run.go`、`service.go`、`dns_config.go`、`dns_hijack.go`、`sys.go`、`cgo_export_android.go`、`*_test.go`） | 主要战场，须严格遵守第 3、4 节约束；C 导出 `narabox_run_root` 供 `libbox.so` 复用 |
| `experimental/libbox/ffi.json` | 构建配置微调（`build.tags` 与上游完全一致，仅将 NDK 版本提取为 `${NDK_VERSION}` 变量） | 仅构建配置 |
| `experimental/libbox/narabox_root_android.go` | Fork 自有（`//go:build android` 空白导入 `experimental/naraboxroot`，使 `libbox.so` 导出 `narabox_run_root` 且不增加任何 FFI 绑定） | 零 FFI 表面变更 |
| `experimental/libbox/command_socket_override.go` + `command_socket_unix.go` + `command_socket_override_test.go` | Fork 自有最小补丁：`SetCommandSocketPath` 让 Android Root TUN 的 standalone 命令客户端能拨到 `<filesDir>/root-tun/command.sock`（默认空值完全走原 `<basePath>/command.sock`，对 VPN/NORMAL 零影响） | 注意 `command_socket_unix.go` 是**被修改的上游文件**（未来合并上游需处理冲突）；仅此一处允许修改 libbox 拨号路径。所有 Root TUN 入口/退出路径必须成对调用/恢复 override（Kotlin 侧 `RootDaemonController.applyCommandSocketPath` 已封装，勿绕过） |
| `.gitmodules` | 指向 Android fork | 不要改动其他三个子模块 URL |
| `clients/android` | Git 子模块（独立仓库，含 `scripts/narabox_launcher.c` 轻量启动器） | 遵循第 5 节 Android 专项规则与两层提交规则 |

> **已完成的上游零触碰还原（2026-12-23）**：`option/` 和 `route/` 目录与上游 `v1.15.0-beta.6` 已做到**逐字节一致**（曾有的 `FindProcess *bool` 魔改已彻底回滚，`route/router_find_process_test.go` 已删除）。原因：上游在 `C.IsAndroid && platformInterface != nil` 时强制开启 `FindLevelOwner` 是 Android VPN 按应用代理所依赖的原版行为；而 `narabox-root` 不注册 `adapter.PlatformInterface`（为 nil），上游原生 `bool` 逻辑在 Root TUN 下天然满足需求，无需改上游结构体。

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
4. **禁止对 `option/` 和 `route/` 重新引入分叉**：
   - `option/`、`route/` 当前与上游零 diff，**严禁**把 `FindProcess` 再改成 `*bool`、严禁在 `route/router.go` 加私有分支，也不要把上游 `bool` 改成 `*bool` 或往 `RouteOptions`/`InboundOptions` 塞私有字段。
   - 如 `narabox-root` 确需特殊配置解释，只允许在 `cmd/sing-box/narabox_root_*` 自己的代码或启动前的配置预处理里完成，不得修改上游解析与路由判断。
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
- **取消与部分失败对称铁律（源于重载丢 DNS 劫持与 IPv6 超时残留审查）**：
  - 带 `ctx` 的多阶段安装/重载函数（如 `applyConfigLocked`、`rootDnsHijack.setup`），**拆除旧状态前必须先检查 `ctx.Err()`**；若在拆完旧规则后发现 `ctx` 已被取消且非停止态，必须恢复旧配置（`lastGoodConfig`）的 DNS 劫持，禁止把仍在运行的服务置于无 DNS 劫持状态。
  - 多阶段安装中途（例如 IPv4 已生效、IPv6 超时/取消）返回错误前，**必须调用 `r.cleanup()`** 撤销已安装的规则/路由。
  - `rollbackConfigLocked` 在进入回滚或因无 `lastGoodConfig`/回滚失败而关闭服务时，**必须先清理失败尝试留下的 DNS 劫持规则**。
- **对齐上游 `sing-tun` 禁止臆测**：凡镜像上游 `sing-tun` 状态机（如 `enableIPv6`、`tproxyEnabled()`、`configureMarks()`、`packetMarkMask()`）的逻辑，必须直接对照 `go list -m -f '{{.Dir}}' github.com/sagernet/sing-tun` 源码核实真实判定条件，严禁用间接字段推断（例如用 `!dns6.IsValid()` 臆测 `enableIPv6 == false`，而忽略了“双栈 TUN + 仅 IPv4 `dns_address`”场景）。

### 3.3 并发与锁顺序

`naraboxRootHandler` 现有的锁和原子变量分工明确，新增代码不得破坏：

- `reloadMu`：串行化所有配置应用/重载/退出清理；在持有 `reloadMu` 时检查 `h.stopping.Load()`。
- `dnsMu`：保护 `dnsHijack` 的 setup/cleanup，只通过 `setupDnsHijack()` / `cleanupDnsHijack()` 方法加锁，禁止在外部直接碰 `h.dnsHijack`。
- **锁嵌套顺序固定为 `reloadMu` → `dnsMu`**，严禁反序获取，防止死锁。
- `stopOnce`：只用来关闭一次 `stopChan`；停止状态标志用 `stopping atomic.Bool`。
- 后台 goroutine 必须监听 `ctx.Done()` 或 `stopChan` 退出（参考 `runAppUIDWatchdog`），不允许无退出的 `for { time.Sleep(...) }` 泄漏协程。

### 3.4 系统命令、netlink 与路径安全

- 所有外部 `iptables` / `ip6tables` 调用统一走 `resolveBinary` + `runIptablesContext`（保留 stderr 文本包装进 error，带命令超时与 `WaitDelay`），不要自己另写一套 `exec.Command` 拼装。
- 清理循环必须**有上限**（参考 `maxChainDeletePasses = 32`），严禁 `for { 删链; 如果报错 continue }` 这种可能死循环的逻辑。
- **路径绝对化全覆盖**：只要启动流程会执行 `os.Chdir(absWorkingDir)`，**所有** CLI 传入的路径参数（`--config-file`、`--base-dir`、`--working-dir`、`--temp-dir`、`--pid-file` 等）必须在 `Chdir` 之前全部通过 `filepath.Abs` 规范化。
- **App 可控目录防符号链接提权**：`narabox-root` 以 root 运行，而 `baseDir`/`workingDir` 属于 App UID 可写目录：
  - `chownRecursive` 必须继续使用 `os.Lchown` 并跳过 `ModeSymlink`；
  - 写入 `baseDir` 下的任何文件（锁文件、PID 文件、`root-tun-dns.rules.tmp` 等）必须使用 `os.OpenFile(..., unix.O_NOFOLLOW, ...)` 并校验 `info.Mode().IsRegular()`（参考 `acquireInstanceLock`、`writePIDFile`、`writeRegularFileNoFollow`），**严禁使用会跟随软链接的 `os.WriteFile`**。
- Unix socket 安全基线不得退化：创建时 `umask(0o077)`，随后 `chown uid:gid` + `chmod 0o660`；启动前清理陈旧 socket 用 `_ = os.Remove(sockPath)`。

### 3.5 Lint 纪律

- 启用检查为 `ineffassign`、`staticcheck`（含大部分规则）、`unused`、`modernize`。
- **禁止通过修改 `.golangci.yml`（例如禁用规则、加排除项）来让自己写的代码过关**。代码不符合 lint 就改代码。
- 不要把 `omitempty` 顺手改成 `omitzero`（`.golangci.yml` 明确注释了：两者 JSON 序列化语义不同）。

---

## 4. 测试编写硬要求

本项目测试最大的约束是：**不能碰宿主机真实网络配置，不能要求运行测试的人是 root**。

1. **纯函数 + `isAndroid` 参数模式（首选）**：
   凡是涉及 Android 与 Linux 差异的解析逻辑，优先写成纯函数，签名形如 `xxxForOS(cfg ..., isAndroid bool)`，再由导出包装函数传入 `runtime.GOOS == "android"`。参考已有的 `parseRootDnsConfigForOS`、`defaultAutoRedirectMarksForOS`、`parseAutoRedirectMarkForOS`。这样能在普通 Linux 开发机上完整覆盖 Android 分支。
2. **netlink 副作用 mock**：
   现有代码用包级函数变量（`netlinkRouteReplace` 等）做替换点。测试替换它们时：
   - 必须用 `t.Cleanup(func() { ... })` 恢复原函数值，防止测试间污染；
   - **严禁调用 `t.Parallel()`**（包级变量不是并发安全的）；
   - 新增类似 mock 变量只允许在 `cmd_narabox_root.go` / `narabox_root_dns_config.go` 内最小范围使用，不得在其他包效仿（其他包优先接口注入）。
3. **不得触碰真实外部命令，但命令/脚本拼装必须可测**：
   单测中不得真的执行 `iptables`、`ip6tables` 或 `ndc`。Go 侧用临时目录假脚本 + `t.Setenv("PATH", ...)` 验证参数；Kotlin 侧拼装 root shell 脚本（如残留清理、启动命令）应优先抽成纯函数（返回脚本文本）并在 JVM 单测中直接断言转义后的路径、变量展开与正则，避免 shell 语法/转义缺陷漏测。
4. **高风险边界必测清单**：
   - **Go 核心**：正常路径、pre-cancel 保留旧状态、中途取消/超时回滚、IPv6 失败回滚 IPv4、无 `lastGoodConfig` 回滚清理、双栈 TUN + 单栈 DNS 的 mark 掩码、Android 保留 fwmark（`0xE31FFFFF`）、非法 UID range（`start > end`）、符号链接拒绝（lock/PID/rules.tmp/chown）。
   - **Android 路由与 CIDR 清洗**：必须同时断言合法默认/半段/保留网段（`0.0.0.0/0`、`0.0.0.0/1`、`::/0`、`::/1`、`0.0.0.0/8`）不被误删，以及非法 loopback/主机未指定地址（`127.0.0.0/8`、`::1`、`0.0.0.0/32`、`::/128`）被过滤。
   - **Android 系统命令解析**：测试样例必须覆盖真实 AOSP 输出格式（如 `cmd package list packages --user all -U` 的单行逗号多 UID `uid:10123,1010123`），而不仅是理想化的单行单 UID。
   - **Android 覆写与合并**：覆盖覆写删除 TUN 后的 VPN 兜底、空节点合并避免非法空 `selector`、嵌套 JSON 键序去重、sing-box 1.15 对象形式参数化 `OutboundReference`、JS 脚本引擎与订阅头解析。
5. **测试命名风格统一**：
   Kotlin 单测统一采用反引号描述性命名（``fun `behavior under condition`()``），与 `RuntimeTunInjectorTest`、`ProfileMergerTest`、`RootPackageResolverTest` 保持一致，避免混用 `method_underscore` 风格。

---

## 5. Android（`clients/android` 子模块）专项规范

1. **Kotlin 格式、导入与静态检查**：
   - 遵守根目录 `.editorconfig`：4 空格缩进、最大行宽 140、UTF-8、LF 换行；业务代码优先使用顶层 `import`，避免在函数体内散落全限定类名（如 `android.content.pm.ApplicationInfo`）。
   - 提交前跑 `./gradlew :app:spotlessApply :app:spotlessCheck` 修格式并验收。
   - 遵守 Compose 习惯，不要随意关闭 detekt 规则或往 `config/detekt/baseline.xml` 塞自己的新违规项。
2. **功能隔离原则（重点）**：
   - Root TUN 相关状态与启停逻辑收敛在 `bg/RootDaemonController.kt`、`bg/RootTunService.kt`；覆写逻辑收敛在 `override/` 包内。
   - **不得改变上游 VPN（`VPNService`）与普通 NORMAL 模式的既有行为**（除非任务明确要求修这两者的 bug）。修改公共设置项或 Service 入口时，必须检查非 Root 路径的分支是否原样保留。
   - **VPN / NORMAL 默认直通规则（硬性）**：`BoxService` 中 `overrideOptions()` 必须保留上游原生实现（把 `Settings.autoRedirect` 与按应用包列表交给 libbox Go 侧 `daemon/instance.go` 处理），不得再返回 `OverrideOptions(false, emptyList(), emptyList())` 清空上游配置。默认无自定义覆写、无显式调参（或开启 `disableAllOverrides`）且 **配置已含 `tun` 入站**时，`compileForVpnOrNormal` 必须原样返回 `rawContent` 字节，不做 JSON 往返。
   - **显式运行模式与覆写后 TUN 兜底契约**：`Settings.detectServiceMode()` 必须尊重显式 `runMode`（`ROOT_TUN`→Root、`NORMAL`→Normal、`VPN`→VPN），**禁止**再退回上游“按 `hasTunInbound(原文件)` 自动降级为 NORMAL ProxyService”的旧逻辑。只要 `runMode == VPN` 且进入了 `ConfigCompiler.compile()`（无论是原始配置缺 TUN，还是启用了自定义覆写/调参），一律传 `ensureTunInbound = true`，确保覆写删除 `tun` 后仍能在编译尾段补回默认 TUN 入站。
   - **CIDR 清洗按字段区分（源于 `0.0.0.0/0` 与 `0.0.0.0/1` 被误删审查）**：`RuntimeTunInjector` 过滤非法前缀时必须区分接口/DNS 地址（`address`/`dns_address` 禁止任意前缀的 `0.0.0.0`/`::` 与 loopback）与路由前缀（`route_address` 保留 `0.0.0.0/0..31` 与 `::/0..127`；`route_exclude_address` 保留 `0.0.0.0/8` 等合法网段，仅剔除 loopback、`0.0.0.0/0`、`::/0`、`/32`、`/128`）。
   - **ROOT_TUN 字段清理完整与上游 1.15 对齐**：
     - `RuntimeTunInjector` 在 `runMode == ServiceMode.VPN` 下禁止删除用户配置里的 `include_uid`/`exclude_interface` 等 TUN 字段；在 `ROOT_TUN` 下启用 `perAppEnabled` 时必须同时清除 profile 残留的 `include_uid_range`/`exclude_uid_range`/`include_android_user`。
     - `ROOT_TUN` 启用 `auto_redirect` 时，除删除 `route.default_mark` 外，必须清理**全部包含 `DialerOptions` 的配置段**（`outbounds`、`endpoints`、`dns.servers`、`http_clients`）中的 `routing_mark`，对齐上游 `common/dialer/default.go` 的冲突校验。
     - `ProfileMerger` 等处理出站引用的逻辑须同时兼容 sing-box `v1.15.0-beta.6+` 的字符串与对象形式参数化 `OutboundReference`（`{"tag": "..."}`）。
     - VPN 下使用 `Settings.perAppProxyList` 时必须先 `substringBefore('#')` 去掉 ROOT_TUN 多用户后缀；`RootPackageResolver` 解析 `cmd package list packages --user all -U` 时必须按逗号拆分多 UID（`uid:10123,1010123`），且 UI 需兼容仅存在于工作空间/副用户的包。
   - **订阅更新与远程下载规则**：`HTTPClient.getWithHeaders` 在 `useProxy == false`（默认）时必须使用 libbox 原生 HTTP 客户端（与上游 `getString` 同栈）；`HttpURLConnection` 仅允许用于用户显式开启的 `useProxy == true` 本地代理路径（VPN 模式下优先读取 `VPNService.activeHttpProxy`）。注意 `useProxy == false` 路径不会强制截断 `maxBytes`，所有远程覆写导入/刷新入口必须自行校验非空与字节上限。
   - **libsu `Shell` 调用铁律（源于线上崩溃教训）**：libsu 一旦创建过主 Shell，再调用 `Shell.setDefaultBuilder` 会抛 `IllegalStateException("The main shell was already created")`，若发生在 Kotlin `object` 的 `init`（`<clinit>`）中会导致整个 App 以 `ExceptionInInitializerError` 闪退且该类永久不可用。
     - **禁止**在 `bg/` 任何文件里直接写 `Shell.cmd(...)` 或调用 `Shell.setDefaultBuilder(...)`；统一走 `bg/LibsuConfig.kt`（`LibsuConfig.job(...).exec()` 或先 `LibsuConfig.ensure()`）。
     - 只有 `LibsuConfig.kt` 和上游 `RootClient.kt`（`init` 委托 `LibsuConfig.ensure()`）允许触碰 `Shell.setDefaultBuilder` 相关配置。
     - 在主线程 `Handler`/Compose `scope.launch` 中执行 Root 权限检查或切换模式时，必须包 `try/catch`、防重入状态锁（`isSwitchingMode`）和超时兜底，禁止并发切换或未捕获异常冒泡到主线程。
   - **Kotlin 拼装 Root Shell 脚本铁律（源于 `.tmp` 错展开与 `sing-box-*` 链漏删审查）**：
     - Kotlin 变量一律在 Kotlin 侧拼完路径与后缀后再 `shellQuote(...)` 嵌入脚本，**严禁**写 `${'$'}{kotlinVar}.tmp` 这类把 Kotlin 变量误当 shell 变量的模板。
     - 清理上游 `sing-tun` iptables 链时，跳转匹配正则必须覆盖 `sing-box` 与 `sing-box-*`（如 `/-j sing-box(-[A-Za-z0-9_.-]+)?( |$)/`），且必须两阶段执行（先全部 `-F` 清空跨链引用，再全部 `-X` 删除）。
   - **Root TUN 与 VPN Service 隔离与生命周期铁律**：
     - **控制 socket 绝不共用**：libbox `CommandServer`（`commandServerListenPort=0`）监听在 `<filesDir>/command.sock`；`narabox-root` 的 `--base-dir` 必须固定为独立子目录 `<filesDir>/root-tun`（通过 `RootDaemonController.rootBaseDir()`），**严禁**改回 `filesDir` 或在清理脚本中删除 `<filesDir>/command.sock`。
     - **探活 socket 不得串线**：`ServiceTransitions.awaitLibboxStopped` 在探测 libbox 控制面之前必须先调用 `RootDaemonController.clearCommandSocketPathOverride()`，确保探测的是 `<filesDir>/command.sock` 而非残留的 `root-tun/command.sock`。
     - **绑定 Service 复用复位与冷启动初始化**：`RootTunService` 在 `onStartCommand()` 必须立即复位 `stoppedIntentionally = false`（防止绑定复用后 `onDestroy()` 漏停守护进程），并在启动协程最前面显式执行 `Settings.dataStore.initialize()` 与 `Application.application.setupLibbox()`（覆盖开机脚本冷启动）。
     - **清理边界**：状态探测（`probeRunning()`）只允许清理 `narabox-*` 自有链和自有规则文件（`includeSharedSingTun = false`），严禁在探针里删除全局 `sing-box`/`sing-box-*` 链或 `table 2022` 的 `ip rule`。
     - **模式切换必须串行且等待完成**：切换 VPN/Normal/Root TUN 或重启服务时，统一走 `bg/ServiceTransitions.kt`（`prepareForSwitch` / `prepareNonRootStart`）。非 Root 启动路径先做纯文件检查 `hasLeftoverState()`，避免给无 Root 用户弹 `su` 授权框。
     - **参数隔离**：Root 专属参数（`tunAutoRedirect`、`tunRootBypassDirect`、`tunOverrideAndroidVpn`、`tunSharedInterfaces`、`tunBypassRuleSetTags`）只允许在 `RootTunService` 和 `RuntimeTunInjector` 的 `ROOT_TUN` 分支生效，禁止传入 `BoxService` 的 VPN 编译参数或在 `VPN` 分支里写入 `default_mark`/`override_android_vpn`/`include_uid` 等 Root 路由项。
   - **Compose 并发状态铁律**：Compose `SnapshotStateMap` / 列表状态项不得直接传入 `Dispatchers.IO` 协程遍历或原地修改；必须在主线程做不可变快照（如 `optionValues.toMap()` 或构造新 `OverrideItem` 副本）后再切后台线程持久化。
3. **配置覆写安全**：
   - 跑 QuickJS 脚本必须保留超时限制（QuickJS native evaluation timeout），防止用户脚本死循环把主进程卡死。
   - `RuntimeTunInjector` 的保底注入逻辑不能被“关闭覆写开关”跳过（见 commit `7d3b2e0`）：Root TUN 要正常工作，TUN inbound 和 DNS 路由注入必须始终生效。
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
gofmt -l cmd/sing-box experimental/naraboxroot experimental/libbox/command_socket_*.go experimental/libbox/narabox_root_android.go route option

# 2. 无 tag 编译（上游 CI 必测项，漏 import/build tag 在这里暴露；输出到 /dev/null 避免在工作区残留二进制）
go build -o /dev/null ./cmd/sing-box

# 3. 带默认 tags + LDFLAGS 编译
go build -tags "$(cat release/DEFAULT_BUILD_TAGS_OTHERS)" \
  -ldflags "$(cat release/LDFLAGS)" \
  -o /dev/null ./cmd/sing-box

# 4. 相关包单元测试（若涉及 linkname 未定义符号报错，在 go test 上加 -ldflags "-checklinkname=0"）
go test -race ./experimental/naraboxroot/ ./cmd/sing-box/ ./route/...
go test -ldflags "-checklinkname=0" ./experimental/libbox/

# 5. Android 目标交叉编译检查（narabox-root 最终跑在 Android 上，只编 linux 不算数！）
CGO_ENABLED=0 GOOS=android GOARCH=arm64 go build \
  -tags "with_quic,with_wireguard,with_utls,with_clash_api,with_openvpn,with_openconnect,with_ikev2,with_sstp,with_usbip,with_tailscale,badlinkname,tfogo_checklinkname0" \
  -ldflags "-X runtime.godebugDefault=multipathtcp=0,tlssha1=1 -checklinkname=0" \
  -o /dev/null ./cmd/sing-box

# 6. 可选但强烈推荐：lint（若本机安装了 golangci-lint）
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

如果用户要求“把上游新版本合进来”（例如从 `v1.15.0-beta.6` 升到下一个 beta）：

1. **先建备份分支或 tag**，命名沿用仓库已有习惯 `backup/pre-<版本标识>-<短hash>`（仓库里已有 `backup/pre-beta5-7430b988` 先例）。
2. 合并前检查子模块：Android 上游分支与 fork 分支也要先在 `clients/android` 内处理，不要在父仓用 `git submodule update --remote` 盲目把 Android 子模块指回上游官方仓库。
3. 冲突解决时必须保住的核心定制点（对照第 1 节表格）：
   - `option/` 与 `route/` 一律直接采用上游版本（保持零 diff），`experimental/naraboxroot/` 与 `cmd/sing-box/cmd_narabox_root.go` 为 Fork 自有文件独立演进。
   - `experimental/libbox/ffi.json` 仅保留 `"${NDK_VERSION}"` 变量（`build.tags` 与上游完全一致）。
   - `experimental/libbox/narabox_root_android.go`（Fork 自有，导出 `narabox_run_root`）、`command_socket_override.go`（Fork 自有）与 `command_socket_unix.go` 的 `SetCommandSocketPath` 补丁（上游修改点）；合并时保留 override 分支，并确认 Android 侧成对恢复默认路径的调用链完整。
4. 合并后同步更新版本号（如有硬编码默认值）：
   - `clients/android/scripts/build_core.sh` 中 `VERSION="${VERSION:-...}"` 的默认版本；
   - `clients/android/version.properties` 中的 `VERSION_NAME`（上游一般自带更新，确认即可）。
5. 跑完第 6 节全部本地验证，确认无误后再交付，不得跳过。

---

最后提醒：本项目的魅力在于**紧贴上游、改动极小**。任何让你“顺手大改上游架构”“为了省事加一堆全局开关”“把 CI 文件改了”的念头，都请先停住，优先用最小、最隔离、可测试的方案实现需求。
