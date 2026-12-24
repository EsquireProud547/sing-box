# NaraBox Fork 修复与验证记录

本文件记录本 fork 相对上游基线（当前 `v1.15.0-beta.6`）的增量审计、修复内容、本地验证结果与已知基线/限制。日常使用、构建与开发规范见 [README.md](README.md)、[root-tun.md](root-tun.md)、[android.md](android.md)、[AI_AGENT_GUIDE.md](AI_AGENT_GUIDE.md)。

## 2026-12-25 — 合并上游 v1.15.0-beta.6 并统一分支名

- **备份**：主仓 `backup/pre-beta6-5b30931b2`、Android 子模块 `backup/pre-beta6-d0d3c56`（沿用 `backup/pre-beta5-*` 标签习惯）。
- **分支**：主仓 `feat/android-1.15.0-beta.5` → `feat/android-1.15.0-beta.6`；Android 子模块 `feat/1.15.0-beta.5` → `feat/1.15.0-beta.6`。
- **上游合并**：主仓合入 `v1.15.0-beta.6`（`ad93cbc1c`，21 文件）；Android 子模块合入上游 `dev` 的 `72d9c4f`（仅 `version.properties`）。CI 文件按上游原样同步（含移除 iOS Go patch 机制），未做 fork 侧 CI 定制。
- **冲突解决**：保留 fork 在 `experimental/libbox/ffi.json` 的 `NDK_VERSION`、`with_gvisor`、`${NDK_VERSION}` 定制，同时合入上游 iOS ARM64 `overlay`；`command_socket_unix.go` 保留 `commandSocketPath()` 覆盖；`go.mod`/`go.sum`/`test/go.mod`/`test/go.sum` 与 `protocol/tailscale/endpoint.go` 采用上游（含 `sing-ffi v0.1.0-beta.6`、`sing-tailscale` 更新与 `TLSConfig.Clone()`）；`clients/android` gitlink 指向子模块新提交 `f980a15`。
- **版本与文档**：`version.properties` 更新为 `VERSION_CODE=765` / `VERSION_NAME=1.15.0-beta.6` / `GO_VERSION=go1.27.5`；`scripts/build_core.sh` 默认版本与 `README.md`、`docs/narabox/{README,android,CHANGELOG,AI_AGENT_GUIDE}.md` 中基线/分支/示例引用统一为 beta.6（历史发布记录保留原样）。
- **本地验证结果**：
  - `gofmt -l cmd/sing-box route option experimental/libbox/command_socket_*.go` 输出为空，通过。
  - `go build -o /dev/null ./cmd/sing-box`（无 tag）通过；全 tag + `release/LDFLAGS` 通过；`CGO_ENABLED=0 GOOS=android GOARCH=arm64` 交叉编译通过。
  - `go test -race -count=1 ./cmd/sing-box/ ./route/...` 通过；`go test -ldflags "-checklinkname=0" ./experimental/libbox/` 通过。
  - `./clients/android/scripts/build_core.sh` 重编 `libbox.aar`、`libbox-legacy.aar`、`jniLibs/arm64-v8a/libboxcore.so` 成功（NDK 30.0.16248370，`sing-ffi v0.1.0-beta.6`）。
  - `./gradlew :app:compileOtherDebugKotlin :app:testOtherDebugUnitTest :app:spotlessCheck :app:assembleOtherDebug` BUILD SUCCESSFUL（3m10s）。
  - 复查：`go vet ./cmd/sing-box/` 通过；带 version ldflags 编译的 `sing-box version` 报 `1.15.0-beta.6` 且 `narabox-root` 子命令参数齐全；升级前后 fork 增量逐文件比对一致（`option/`、`route/` 与上游零 diff，narabox-root 5 文件与 libbox 补丁逐字节一致）；三份原生库内置版本字符串均为 `1.15.0-beta.6`。
- **远端状态**：已按「子模块 → 主仓」顺序推送至各自 `origin`（新分支与备份标签），未向 `upstream` 推送。

## 2026-12-24 — 同类启动/停止问题排查与清理

在修复 Root TUN 自取消与 VPN `Bad address` 后，继续按同类问题（广播/状态自取消、非法 TUN 配置导致 `VpnService.Builder` 抛错、启动/停止时机竞态）全量排查客户端：

- **VPN 包名白/黑名单冲突崩溃**：`VpnService.Builder` 同时调用 `addAllowedApplication` 与 `addDisallowedApplication` 会抛 `UnsupportedOperationException`；sing-box 会把 profile 的 `include_package`/`exclude_package` 与 App 的 per-app 设置 append 合并，两者同时非空时整个 VPN 启动失败。新增纯逻辑 `VpnPackagePolicy`：清洗 `#userId`/空项/重复项；冲突时优先 include 并丢弃 exclude（打 Warn），`VPNService.openTun()` 的包名添加改为 `tryAddApplication` 捕获任意异常并记录。
- **非法 TUN 地址/路由/代理/MTU 导致启动失败**：
  - `RuntimeTunInjector` 对所有模式清洗 `address`/`dns_address`/`route_address`/`route_exclude_address` 中的 loopback（`127.0.0.0/8`、`::1`）与 unspecified（`0.0.0.0`、`::`）条目；地址全部非法时回退 `172.19.0.1/30`；空路由列表移除键。不再依赖 `VPNService` 单点捕获。
  - `VPNService.openTun()` 对 `setMtu`（<=0/溢出后为负跳过）、`setHttpProxy`（host 为空或端口不在 1..65535 跳过）、`addAddress`/`addDnsServer`/`addRoute`/`excludeRoute`（含 API<33 legacy range）均兜底；若全部地址被跳过则回退默认地址；若 IPv4/IPv6 路由全部被跳过则回退对应默认路由；`RoutePrefix.toIpPrefix()` 改用 `android.net.InetAddresses.parseNumericAddress`（不做 DNS 解析）。
- **停止/生命周期响应性**：
  - `RootTunService.stopService()` 在存在排队/在途 reload 时先 `RootDaemonController.stop()` 打断阻塞的同步命令客户端 RPC，再进清理锁，避免停止按钮被 reload 拖到 45s 超时。
  - `RootTunService.onStartCommand` 启动协程兜底捕获未预期异常并 `stopAndAlert(Alert.StartService)`，不再卡在 `Starting`；`RootDaemonController.start()` 的兜底 catch 也执行 `stopInternal()` 清理半启动状态。
  - `ServiceTransitions.awaitLibboxStoppedInternal` 将探测超时按“仍存活”处理，不再把繁忙的旧服务误判为已停止而抢跑 Root TUN 启动。
  - `VPNService.onRevoke()` 改为向主线程 `Handler.post`，避免主线程 `runBlocking` 死锁/ANR。
- **测试**：新增 `VpnPackagePolicyTest`（3 例）；`RuntimeTunInjectorTest` 增加 loopback/unspecified 清洗、地址回退、仅 loopback 路由移除键（VPN/ROOT_TUN 双模式，共 14 例）。`compileOtherDebugKotlin`、`testOtherDebugUnitTest`（25 例通过）、`spotlessCheck`、`assembleOtherRelease` 全通过。
- **本轮 Release 产物**：`NaraBox-1.15.0-beta.5-arm64-v8a.apk` / `universal.apk` — 59,948,350 bytes，SHA-256 `1413207ab01355d9b94a7e25a58b9cca1892757053e512ba7c04ea2a8f9dfc1d`（签名证书不变，仅 Kotlin 层修复）。

## 2026-12-24 — Root TUN / VPN 启动失败修复（热修复）

真机反馈：ROOT TUN 打开后立即进入“停止中”，VPN Service 报 `configure tun interface: Bad address`。定位到两个独立缺陷并修复：

- **ROOT TUN 自取消**：`RootTunService.startInternal()` 启动内核 TUN 前调用 `BoxService.stop()`，其向整个包广播 `SERVICE_CLOSE`，被 `RootTunService` 自己的 receiver 收到后调用 `stopService()`，把正在运行的 `startJob` cancel 掉并置 `Status.Stopping`。修复：新增 `BoxService.stopBoxOnly()`（附 `EXTRA_SKIP_ROOT` extra 的 `SERVICE_CLOSE`），`RootTunService` receiver 对该 extra 直接忽略；`startInternal` 改调 `stopBoxOnly()`。
- **VPN Service `Bad address`**：`RuntimeTunInjector` 在开启 `bypassPrivateNetwork` 时把 `127.0.0.0/8`、`::1/128` 写入 `route_exclude_address`；Android 37 的 `VpnService.Builder.excludeRoute()` → `check()` 对 loopback 地址抛 `IllegalArgumentException("Bad address")`，整个 VPN 启动失败。修复：移除私网排除列表中的 loopback 条目（loopback 本就不会进 TUN）；同时 `VPNService.openTun()` 对 `addAddress`/`addDnsServer`/`addRoute`/`excludeRoute`（含 API<33 的 legacy range）加带日志的 `IllegalArgumentException` 兜底，避免用户 profile 内的非法/loopback 路由中断 VPN 启动。
- 补充 `RuntimeTunInjectorTest` 断言排除列表不含 loopback。本轮仅修改 `clients/android`，未触碰 Go 核心；`compileOtherDebugKotlin`、`testOtherDebugUnitTest`、`spotlessCheck`、`assembleOtherRelease` 全部通过。

### 热修复 Release 构建（2026-12-24 02:32）

- `assembleOtherRelease`（5m15s）产物同路径 `clients/android/app/build/outputs/apk/other/release/`：
  - `NaraBox-1.15.0-beta.5-arm64-v8a.apk` / `NaraBox-1.15.0-beta.5-universal.apk` — 59,951,286 bytes，SHA-256 `501a92d53a2a9ab04d0842a65e8d3f27659caecfc6e714e08365bc0df38c7fc4`
- 签名证书同上（`CN=NaraBox Temp`，V2 校验通过）；内置 `libbox.so` 与 `libboxcore.so` 未变（仅 Kotlin 层修复）。

## 2026-12-24 — Root TUN 控制面、生命周期与 DNS 劫持加固

### 修复与加固

**控制面 / 客户端拨号路径**
- 新增 `libbox.SetCommandSocketPath`（`experimental/libbox/command_socket_override.go` + `command_socket_unix.go` 补丁），Android 在 Root TUN 运行期间把 libbox standalone 命令客户端从 `<filesDir>/command.sock` 切到 `<filesDir>/root-tun/command.sock`，退出/确认无进程时恢复默认；VPN/NORMAL 模式保持上游默认行为。
- `Application.setupLibbox()` 在 `ROOT_TUN` 模式下按磁盘状态同步一次；`probeRunning()` 在 daemon 存活但 socket 瞬时未就绪时不再清掉 override；`applyCommandSocketPath` 加锁去重并记录 native 异常日志。

**生命周期 / 并发**
- 信号在 `runNaraboxRoot` 入口、任何副作用前注册；独立信号 goroutine 分发 `termChan`/`hupChan`，启动阶段可被 TERM 中断并走 `failCleanup`，启动阶段 SIGHUP 仅告警忽略；就绪后 SIGHUP 重载在独立 goroutine 执行，由 `reloadMu` 串行。
- `ServiceStop()` 置 `stopping` 并 cancel；`cleanup()` 先 cancel 再等 `reloadMu`；reload 的 `ctx` 贯穿 `StartOrReloadService`、DNS 劫持安装与 `lastGoodConfig` 提交前，取消/超时（含 Android 45s 超时）自动回滚，避免内存配置与磁盘配置分叉。
- iptables 安装受 `iptablesSetupBudget=8s`、清理受 `iptablesCleanupBudget=5s` 总预算约束，单命令仍 15s 超时 + 1s `WaitDelay`；`ndc` 刷新超时 2s；删除 `narabox-*` 链时最多 32 轮跳转删除。
- `rollbackConfigLocked` 区分“服务回滚失败”与“服务已回滚但 DNS 劫持恢复失败”，不再误报 `(rollback also failed)`；无 `lastGoodConfig` 时返回错误而非谎报成功。
- 单实例：`<base-dir>/root-tun.lock` 以 `O_NOFOLLOW` + 普通文件校验后 `flock(LOCK_EX|LOCK_NB)`；PID 文件 `O_NOFOLLOW` 写入；socket `chmod` 错误上报；`--uid`/`--gid` 任一传入即按 `-1` 语义 chown；启动失败路径补齐 working-dir `chown`；未尝试 DNS 劫持前不空跑 iptables。

**DNS 劫持**
- mark 豁免逐位对齐上游 `sing-tun` 的 `configureMarks`/`packetMarkMask`（Android tproxy 单 bit 搜索 + 候选回退、非 Android `outputMarkMask` + tproxy 搜索、`packetMarkMask` 差异），并显式接收 `enableTProxy`：auto_redirect IPv6 block 分支按 IPv6 地址族缺失传 `false`。
- 仅当存在可用 IPv4 DNS 时才在 IPv6 NAT 失败后降级为阻断；`ip6tables` 缺失、多个 hijack tun、包名/MAC/接口过滤仅卸载 owner 规则时打 Warn；UID range `start > end` 拒绝；`rules` 文件写/重命名失败打 Warn 并清理 `.tmp`。
- DNS NAT/REJECT 规则补齐本机/链路本地/组播/广播例外（`169.254.0.0/16`、`224.0.0.0/4`、`255.255.255.255`、`fe80::/10`、`ff00::/8`）与 `! -o lo`；文档记录 `--uid-owner 0 RETURN` 的适用范围。

**Android 客户端（clients/android）**
- `stopInternal` 先恢复默认 socket 路径，清理放 `try/finally`；等 `SIGTERM` 9s（覆盖 5s iptables + 1s gRPC + 2s ndc）后再 `SIGKILL`。
- `RootTunService.onDestroy` 改在独立线程执行 stop（15s 超时），不再主线程 `runBlocking` 阻塞触发 ANR；早期启动失败分支复用 `stopInternal()` 回收产属主与残留。
- 残留清理 `clean_chain` 跳转删除上限 16→32（与 Go 对齐），清理 rules `.tmp`，`runResidualCleanupShell`/chown 包 `runCatching`。

**测试与文档**
- 新增/加强单测：mark 豁免（Android true/false、非 Android）、`autoRedirectOutputMarkMask`、多 tun/过滤告警解析、锁与 PID 符号链接拒绝、`deleteChainFully` 逐跳停止与总预算、handler `ServiceStop`/Reload-after-stop、无 `lastGoodConfig` 回滚错误、`chownRecursive` 符号链接跟踪（注入 `lchown`）、本地 DNS 例外与 `! -o lo` 规则断言、`SetCommandSocketPath` 覆盖/恢复。
- 文档同步：`root-tun.md`（参数示例、握手、信号/清理预算、回滚语义、DNS 细节）、`android.md`（控制面路径、停止时序、release 打包与 detekt 说明）、`README.md`（文件清单、构建/验证命令）、`AI_AGENT_GUIDE.md`（清单与合并保点）、新增本文件。

### 本地验证结果（2026-12-24）

- Go：`gofmt -l cmd/sing-box experimental/libbox/command_socket_*.go` 为空；`go vet ./cmd/sing-box/` 通过；`go test -race -count=1 ./cmd/sing-box/` 通过；`go test -ldflags "-checklinkname=0" ./experimental/libbox/` 通过。
- Go 编译：`go build ./cmd/sing-box`（无 tag）通过；默认全 tag + `release/LDFLAGS` 通过；`go build ./experimental/libbox` 通过；`CGO_ENABLED=0 GOOS=android GOARCH=arm64` 交叉编译通过。
- 冒烟：正常启动/停止、坏配置 SIGHUP 回滚、第二实例被 flock 拒绝且不影响首实例、启动早期（250ms）SIGTERM 走清理退出（exit 0，socket 清理）、退出后重启成功。
- Android：`clients/android/scripts/build_core.sh` 重建 `libbox.aar`、`libbox-legacy.aar`、`jniLibs/arm64-v8a/libboxcore.so` 成功；`./gradlew :app:compileOtherDebugKotlin :app:testOtherDebugUnitTest :app:spotlessCheck :app:assembleOtherDebug` 通过；Release 打包见下方“Release 构建记录”。

### 已知基线 / 限制

- `./gradlew detekt` 在干净 HEAD 即报约 2528 条历史问题（无 `baseline.xml`），不作为门禁；门禁为 `spotlessCheck` + Kotlin 编译 + 单元测试。
- 进程进入 Go runtime 并执行到 `signal.Notify` 之前（数十毫秒级）收到 SIGTERM 只能默认终止；此窗口尚无任何文件/规则副作用。
- 本机未安装 NDK 28.0.13004108，`build_core.sh` 按其规则回退使用本机最新 NDK 30.0.16248370 完成构建；`app/build.gradle.kts` 的 `ndkVersion` 仍声明 28。
- `parseUIDListAndRanges` 对 `start > end` 的拒绝严于上游 `protocol/tun`；`tableIndex` 在 `auto_route=false` 时仍按 `DefaultIPRoute2TableIndex (2022)` 处理；`probeRunning` 的轻量残留清理不会主动扫描 table 2022（仅完整 `stopInternal` 会）。
- 未向远端 push 任何分支/子模块。

## Release 构建记录

### 2026-12-25 — `assembleOtherRelease`（1.15.0-beta.6 / versionCode 765）

- 命令：`cd clients/android && ./gradlew :app:assembleOtherRelease -Dorg.gradle.jvmargs="-Xmx3072m -XX:MaxMetaspaceSize=1024m" --max-workers=2`（BUILD SUCCESSFUL，7m58s；含 R8 `minifyOtherReleaseWithR8`、`lintVitalOtherRelease`、`packageOtherRelease`）。
- 产物目录：`clients/android/app/build/outputs/apk/other/release/`
  - `NaraBox-1.15.0-beta.6-arm64-v8a.apk` — 59,980,830 bytes，SHA-256 `a73108ba016a262566c72db050f4d77d343eed3a968503debc766479397c8ca2`
  - `NaraBox-1.15.0-beta.6-universal.apk` — 同内容（仅 arm64 ABI），SHA-256 同上
- 内容校验：`lib/arm64-v8a/libbox.so`（68,379,856 bytes）与 `lib/arm64-v8a/libboxcore.so`（62,718,210 bytes）均打入 APK，内置版本字符串均为 `1.15.0-beta.6`；manifest 为 `io.narabox.android`，`versionCode=765` / `versionName=1.15.0-beta.6`。
- 签名校验（`apksigner verify`，build-tools 37.0.0）：V2 通过；证书 `CN=NaraBox Temp, OU=Dev, O=NaraBox, L=Dev, ST=Dev, C=CN`，证书 SHA-256 `4d121241282308442175a2cad3157e13305e57183d9095c66e64e33b79399779`（与上一版相同的测试用临时证书，非发布正式证书）。
- 构建环境：JDK 21、Android SDK compileSdk 37、NDK 30.0.16248370（本机未装 28，脚本回退）、`sing-ffi v0.1.0-beta.6`、Gradle Wrapper 9.7.0。

### 2026-12-24 — `assembleOtherRelease`（1.15.0-beta.5 / versionCode 764）

- 命令：`cd clients/android && ./gradlew :app:assembleOtherRelease -Dorg.gradle.jvmargs="-Xmx3072m -XX:MaxMetaspaceSize=1024m" --max-workers=2`（BUILD SUCCESSFUL，5m58s；含 R8 `minifyOtherReleaseWithR8`、`lintVitalOtherRelease`、`packageOtherRelease`）。
- 产物目录：`clients/android/app/build/outputs/apk/other/release/`
  - `NaraBox-1.15.0-beta.5-arm64-v8a.apk` — 59,951,022 bytes，SHA-256 `4da98c9a58476fd14545db86ca4b8b32b7ba23513c7c3c67c3d96fa73186c877`
  - `NaraBox-1.15.0-beta.5-universal.apk` — 同内容（仅 arm64 ABI），SHA-256 同上
- 内容校验：`lib/arm64-v8a/libboxcore.so`（62,718,210 bytes，Root TUN 可执行文件）与 `lib/arm64-v8a/libbox.so`（68,345,232 bytes）均打入 APK。
- 签名校验（`apksigner verify`，build-tools 37.0.0）：V2 通过；证书 `CN=NaraBox Temp, OU=Dev, O=NaraBox, L=Dev, ST=Dev, C=CN`，证书 SHA-256 `4d121241282308442175a2cad3157e13305e57183d9095c66e64e33b79399779`（由本机 `app/narabox-temp.keystore` 签名，测试用临时证书，非发布正式证书）。
- 构建环境：JDK 21、Android SDK compileSdk 37、NDK 30.0.16248370（本机未装 28，脚本回退）、Gradle Wrapper 9.7.0。
