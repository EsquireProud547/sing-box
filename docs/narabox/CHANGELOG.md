# NaraBox Fork 修复与验证记录

本文件记录本 fork 相对上游基线（当前 `v1.15.0-beta.7`）的增量审计、修复内容、本地验证结果与已知基线/限制。日常使用、构建与开发规范见 [README.md](README.md)、[root-tun.md](root-tun.md)、[android.md](android.md)、[AI_AGENT_GUIDE.md](AI_AGENT_GUIDE.md)。

## 2026-12-28 — 升级上游基线至 `v1.15.0-beta.7` 并同步分支名

**分支与备份**
- 备份分支：`sing-box` 已建 `backup/pre-beta7-12ffe7c50`，`clients/android` 已建 `backup/pre-beta7-b92c15b`；
- 新开发分支：`sing-box` 与 `clients/android` 均统一使用 `feat/1.15.0-beta.7`。

**上游合并与定制对齐**
- **Go 核心（`sing-box`）**：合并上游 tag `v1.15.0-beta.7`（含 NetBird endpoint/DNS 支持、DNS PTR 规则匹配、HTTP/3 与 QUIC BBR 修复、Go 1.27.5 / `sing-tun v0.9.7-0.20261228091243-a487cbded42e` 升级）；`option/`、`route/`、`daemon/`、`protocol/` 保持与上游 `v1.15.0-beta.7` **逐字节零 diff**；`experimental/libbox/ffi.json` 同步上游新增 `"with_netbird"` 等构建标签并仅保留 `"${NDK_VERSION}"` 占位符；`experimental/libbox/command_socket_unix.go` 与 `experimental/naraboxroot/` 定制完好保留。
- **Android 客户端（`clients/android`）**：合并上游 `39bf570`（`Bump version 1.15.0-beta.7`，含 NetBird 管理界面、`VERSION_NAME=1.15.0-beta.7`、`VERSION_CODE=767`、`GO_VERSION=go1.27.5`）；同步更新 `scripts/build_core.sh` 默认版本 `VERSION="${VERSION:-1.15.0-beta.7}"`；针对 beta.7 新增的 `option/netbird.go` `endpoints[].relay_dialer` 补齐 `RuntimeTunInjector.stripRoutingMarks` 与 `ProfileMerger`（重映射与悬空清理）支持。

**本地验证、重编与真机实测结果**
- Go：`gofmt` clean、`go vet` 通过、`go test -race -count=1 ./experimental/naraboxroot/ ./cmd/sing-box/ ./route/...` 通过（`naraboxroot` 25.564s、`route/rule` 1.034s）、`go test -count=1 -ldflags "-checklinkname=0" ./experimental/libbox/` 通过；无 tag / 默认 tags + LDFLAGS / `android/arm64`（含 `with_netbird`） / `darwin/arm64` / `windows/amd64` 全部编译通过。
- 原生核心：`./clients/android/scripts/build_core.sh` 重编通过（`libbox.aar` 27M、`libbox-legacy.aar` 22M、`libboxcore.so` 5.9K，`narabox_run_root` 导出校验通过）。
- Android：`./gradlew :app:spotlessApply :app:spotlessCheck :app:compileOtherDebugKotlin :app:compilePlayDebugKotlin :app:compileOtherLegacyDebugKotlin :app:testOtherDebugUnitTest :app:assembleOtherDebug` 全部通过（`BUILD SUCCESSFUL in 3m 22s`，**20 类 187 例单测 0 失败 0 跳过**，`NaraBox-1.15.0-beta.7-arm64-v8a-debug.apk` 81M）；`:app:assembleOtherRelease` 构建通过（`BUILD SUCCESSFUL in 8m 13s`，R8 + `lintVitalOtherRelease` + 签名，`NaraBox-1.15.0-beta.7-arm64-v8a.apk` 36M / `universal.apk` 36M）。
- 真机 ADB 实测（`adb install -r` 覆盖安装 Release APK，设备 `c7d79587`，`versionName=1.15.0-beta.7` / `versionCode=767`）：`io.narabox.android` 与 `libboxcore.so narabox-root` 启动正常（`sing-box started (5.05s)`），`root-tun/command.sock`（`0660 u0_a350:u0_a350`）与 `narabox` TUN（`172.19.0.1/30`、`fdfe:dcba:9876::1/126`）正常发布；UID 2000 实测 `www.baidu.com` 解析国内 IP `111.45.11.5`（`42.5ms`）并命中 `reverse_mapping`，`api.x.com` 命中 FakeIP `198.18.0.9`、`found fakeip domain: api.x.com` 并经代理节点按域名直拨 `api.x.com:443` 收到 HTTP 响应；`narabox-dns-v6blk` 拦截 `fe80::/10` UDP/53 计数由 `0` 增至 `3`（`RETURN` 为 `0`），`sing-box-local-11` UDP/53 DNAT 计数由 `0` 增至 `3`；`logcat` 零崩溃。

## 2026-12-28 — 第二十二轮 全量深度审计、同类隐患根治、规范整改与真机实测

**Go 核心（`experimental/naraboxroot/`）**
- **非 `auto_redirect` 双栈 IPv6 NAT 失败回退防重复跳转与多网卡 `netId` 缓存刷新**（`dns_hijack.go`、`hardening_test.go`）：
  - 非 `auto_redirect` 双栈下 `setupIPv6Nat()` 失败回退至全量 `setupIPv6Block(..., linkLocalOnly=false)` 前先调用 `cleanupIPv6BlockOnSetupFailure()` 拆除先前安装的 `linkLocalOnly` `narabox-dns-v6blk`，消除 `ip6tables -t filter OUTPUT` 重复叠加跳转及原子拆链 `Too many links`；
  - `flushAndroidDnsCache()` 合并去重 `AF_INET` 与 `AF_INET6` 两张规则表的活跃 `netId`（`extractAndroidNetIDsFromRuleSets`，上限 16），覆盖 IPv6-only 网络；
  - 新增 `TestIPv6NatFailureCleansLinkLocalBlockBeforeFullBlock` 并扩充 `TestExtractAndroidNetIDsFromRules`（Go 单测扩展至 75 例）。

**Android 客户端（`clients/android`，commit `b92c15b`）**
- **Root TUN / VPN 服务生命周期、FD/资源泄漏与 Android 10+ 缓存刷新修复**（`RootDaemonController.kt`、`RootTunService.kt`、`BoxService.kt`、`VPNService.kt`、`DefaultNetworkMonitor.kt`、`RootClient.kt`、`RootPackageResolver.kt`、`StreamingRootProcess.kt`、`DebugInfoExporter.kt`）：
  - `RootDaemonController.buildResidualCleanupScript()` 补齐纯 POSIX `sh`（零 `awk`）的 Android 10+ `ndc resolver flushnet <netId>` 刷新，对齐 Go 侧 `ba39fa801` 并透传 `clean_rc`；
  - `RootTunService` 在冷恢复守护进程（`launchGeneration == 0L`）时保留 `expectedGeneration = 0L` 传给 `stop()`，不再折为 `null` 绕过代际守卫；
  - `BoxService` 将 `closeCommandServer()` 包入 `NonCancellable` 修复启动取消泄漏 `CommandServer`/`command.sock`，以 `AtomicReference` + `replaceFileDescriptor()` 根治 VPN 重载 TUN `ParcelFileDescriptor` 泄漏，修复 `serviceStop()` 状态卡死 `Status.Starting` 及 `onDestroy()` 资源泄漏；`VPNService.systemProxyAvailable`/`systemProxyEnabled` 补 `@Volatile`；
  - `DefaultNetworkMonitor` 增加 `defaultNetwork == newNetwork` 守卫防止旧接口覆盖；`RootClient` 确保 `RootService.unbind()` 始终主线程执行并同步 `@Volatile` 字段；`StreamingRootProcess` 补齐预取消关闭独立 `su` shell；`DebugInfoExporter` 修复无权文件空 ZIP 条目、命令 15s 超时（兼容 API 24/25 `lintVital`）与日志/LSPosed 日志脱敏；移除 `RootPackageResolver.resolveUidsStrict()` 等死代码与内联 FQCN。
- **1.15 Schema、覆写/合并管线、订阅重启与 UI/DB 并发规范整改**（`SubscriptionUpdateCoordinator.kt`、`UpdateProfileWork.kt`、`DeclarativePatcher.kt`、`ProfileMerger.kt`、`JsOverrideEngine.kt`、`RuntimeConfigHelper.kt`、`YamlJsonCodec.kt`、`HTTPClient.kt`、`ExitInfoClient.kt`、`ProfileManager.kt`、`BaseViewModel.kt`、`DashboardViewModel.kt`、`EditProfileViewModel.kt`、`NewProfileViewModel.kt`、`ProfileImportHandler.kt`、`MainActivity.kt`、`AppSettingsScreen.kt`、`ServiceSettingsScreen.kt`、`ProfileOverrideScreen.kt`、`PerAppProxyScreen.kt`、`NetworkTuningScreen.kt`、`OverrideListScreen.kt`、`OverrideImportHelper.kt`、`EditOverrideScreen.kt`、`ScriptOptionsSheet.kt`、`ProfilesCard.kt`、`scripts/narabox_launcher.c`、`scripts/build_core.sh`）：
  - `SubscriptionUpdateCoordinator.applyReloadInternal()` 在 `stopEverything()` 前捕获 `wasStartedByUser` 修复合并重启永不拉起并在取消时保留 `restartRequired`；
  - `DeclarativePatcher` 修复 `selector`/`urltest` 含 1.15 对象形式 `OutboundReference` 时误触发 tag 合并；`ProfileMerger` 改用后序 DFS 拓扑序处理副配置传递式内置出站并支持单对象 `services[].mesh_with`；`JsOverrideEngine` 改用 `withTimeoutOrNull` 不再吞外层 `TimeoutCancellationException`；`RuntimeConfigHelper` 在 `profileId == null` 时纳入全局覆写校验；`YamlJsonCodec` 支持 `{` 开头 YAML flow mapping；`HTTPClient`/`OverrideImportHelper` 统一 BOM 与 HTML 错误页拦截；
  - `BaseViewModel.updateState()` 改为原子 `_uiState.update`；`ProfileManager` 增加 `mutationMutex`、删库同步删文件并重置失效 `selectedProfile`；`DashboardViewModel.moveProfile()` / `EditProfileViewModel.saveChanges()` / `UpdateProfileWork` 均加锁回读防并发覆盖；全量清理吞 `CancellationException`、非主线程改 Compose 状态、页级 `rememberCoroutineScope` 持久化与未脱敏错误提示；`narabox_launcher.c` 增 `readlink` 截断检查，`build_core.sh` 适配 `set -u` 与 `llvm-nm`；
  - 统一第 18 轮 4 个单测文件为反引号命名与 `runTest`，Android 单测扩展至 **20 类 187 例**（0 失败 0 跳过）。

**本地验证、重编与真机实测结果**
- Go：`gofmt` clean、`go vet` 通过、`go test -race -count=1 ./experimental/naraboxroot/ ./cmd/sing-box/` 通过（`26.877s`）、`go test -count=1 -ldflags "-checklinkname=0" ./experimental/libbox/` 通过；无 tag / 默认 tags / `android/arm64` / `darwin/arm64` / `windows/amd64` 全部编译通过。
- 原生核心与 APK：`./clients/android/scripts/build_core.sh` 重编通过（`libbox.aar` 25M、`libbox-legacy.aar` 21M、`libboxcore.so` 5.9K，`narabox_run_root` 导出校验通过）；`spotlessCheck`、`compileOtherDebugKotlin`、`compilePlayDebugKotlin`、`compileOtherLegacyDebugKotlin`、`testOtherDebugUnitTest`（20 类 187 例全过）及 `assembleOtherDebug`（138M）/ `assembleOtherRelease`（34M，R8 + `lintVital` + 签名）全部构建通过。
- 真机 ADB 实测（`adb install -r` 覆盖安装 Release APK，设备 `c7d79587`）：`narabox-root`（PID `32479`）、`narabox` TUN（`172.19.0.1/30`、`fdfe:dcba:9876::1/126`）与 `root-tun/command.sock` 正常发布；`www.baidu.com` 经 `dns_cn_doh` 返回国内真实 IP `111.45.11.5` 并命中 `reverse_mapping`；`api.x.com` 返回 FakeIP `198.18.0.9`、`found fakeip domain: api.x.com` 并经代理节点按域名直拨 `api.x.com:443` 收到 HTTP 响应；`narabox-dns-v6blk` 拦截 `fe80::/10` UDP/53 计数由 `34` 增至 `47`（`RETURN` 为 `0`）；`logcat` 零崩溃。

## 2026-12-28 — 第二十一轮 同类 DNS / Netfilter / 路由注入隐患全量排查修复与开发规范沉淀

**Go 核心（`experimental/naraboxroot/`）**
- **补齐双栈 `auto_redirect` 失败 `tproxyMark` TCP-53 兜底拦截**（`dns_config.go`、`dns_hijack.go`、`narabox_root_test.go`、`hardening_test.go`）：`autoRedirectIPv6BlockMarksForOS` 返回完整 `tproxyMark` 掩码结构体；`narabox-dns-v6blk` 在 `linkLocalOnly` 模式下同步对停留在 `! -o lo` 的 `tproxyMark`（`0x800000/0xe00000`）TCP 53 包执行 `REJECT --reject-with tcp-reset`，补齐 `oif`-bound 非 `fe80::` IPv6 TCP 53 逃逸路径。

**Android 客户端（`clients/android`）**
- **修复 `RuntimeTunInjector` 4 处同类路由/FakeIP/IPv6 注入隐患**（`RuntimeTunInjector.kt`、`RuntimeTunInjectorTest.kt`）：
  - `ensurePrivateIpBypassRule()` 补全真实 `direct` `outbound`（优先复用纯 `direct` 出站，必要时注入唯一 `narabox-direct`），解决 `sing-box` `route/route.go` 在 `sniff` 后进入用户态 `matchRule()` 时跳过无 `outbound` 的 `action: "bypass"` 规则导致私网流量误走代理的问题；
  - 改为扫描全规则表并插入到**最后一条** `sniff`/`hijack-dns`/`protocol: dns` 规则之后（避免中间夹有 `port: 853 reject` 等规则时把 `ip_is_private` 插到 `hijack-dns` 之前），并在检测已有规则时排除 `invert: true`；
  - VPN 与非 `auto_redirect` 模式下开启 `bypassPrivateNetwork` 时，自动检测候选私有 CIDR 是否与 `dns.servers` 中的 `fakeip` 网段（如旧配置常见 `fc00::/18` 落入 `fc00::/7`）或外部 `tun.dns_address` 重叠，跳过冲突 CIDR 并回退规则级 `ip_is_private -> direct`；
  - 关闭 TUN IPv6（`ipv6Enabled = false`）时同步剥离同时配有 `inet4_range` 的 `fakeip` 服务器的 `inet6_range`，防止 IPv4 DNS 返回不可路由的 FakeIPv6。
- **补充 UID 0 绕过风险文案**（`values/strings.xml`、`values-zh-rCN/strings.xml`）：明确提示“绕过 Root”会跳过 Android `netd`，导致系统 DNS 劫持与 FakeIP 失效。
- **单测扩展至 20 类 180 例**：新增 3 条回归用例覆盖 `ensurePrivateIpBypassRule` 插入顺序与 `outbound`/`invert`、VPN 模式下 `fc00::/18` FakeIPv6 与 `fc00::/7` 冲突规避，以及关闭 IPv6 剥离 `fakeip.inet6_range`。

**开发规范沉淀（`docs/narabox/`）**
- 在 [AI_AGENT_GUIDE.md](AI_AGENT_GUIDE.md) 新增 **§3.6《Root TUN / Netfilter / Android DNS / 配置注入防回归自查清单（实机教训沉淀）》**，系统规定 Netfilter 钩子顺序与重路由核查、Android `netd` `0x20000` 禁区、UID 0 耦合、`matchRule()` `bypass` + `outbound` 语义、跨层 CIDR/FakeIP/IPv6 冲突检查及真机 ADB 实测验证 SOP；同步更新 [root-tun.md](root-tun.md) 与 [android.md](android.md)。

**本地验证与重编结果**
- Go：`gofmt` clean、`go vet ./cmd/sing-box/ ./experimental/naraboxroot/` 通过、`go test -race -count=1 ./experimental/naraboxroot/ ./cmd/sing-box/` 通过（74/74，25.796s）。
- Android：`./gradlew :app:spotlessCheck :app:compileOtherDebugKotlin :app:compilePlayDebugKotlin :app:compileOtherLegacyDebugKotlin :app:testOtherDebugUnitTest` 全部通过（20 类 180 例 0 失败）。
- 原生核心与 APK：`./clients/android/scripts/build_core.sh` 与 `:app:assembleOtherDebug :app:assembleOtherRelease` 构建成功（R8 + `lintVital` + 签名）。

## 2026-12-28 — 第二十轮 真机 ADB 实测根治 Android `netd` 绕过 `narabox-dns-*` 劫持与 `fe80::/10` 阻断失效

**根因定位（Android 17 / API 37 真机 `adb shell` 实测）**
- 通过真机 `ip6tables -t filter -nvL narabox-dns-v6blk` 与 `/proc/net/nf_conntrack` 抓到两条同时导致 Android `netd` 系统 DNS 逃逸的叠加缺陷：
  1. **`mangle OUTPUT` 先于 `filter OUTPUT` 执行，导致 `inputMark` / `tproxyMark` 豁免直接放行重路由失败的 `fe80::1%wlan0:53`**：`sing-tun` 在 `ip6tables -t mangle OUTPUT` 先给 `netd` 发往 `fe80::1%wlan0:53` 的包打上 `inputMark`（`0x400000`）或 `tproxyMark`（`0x800000`），随后内核因 `sin6_scope_id = wlan0` 拒绝改路由至 `narabox`/`lo`、保持 `-o wlan0` 进入 `filter OUTPUT`；原 `narabox-dns-v6blk` 盲目豁免 `0x400000/0xe00000` 与 `0x800000/0xe00000`，导致 149/149 个逃逸包全部命中 `RETURN`，`REJECT` 命中为 0；
  2. **Android `netd` 所有系统 DNS 套接字均携带 `protectedFromVpn` 位（`0x20000`，实测 conntrack 标记 `0x0F0068` / `0x4F0068`）**：原 `narabox-dns-v6blk`、`narabox-dns-out`、`narabox-dns-mark` 无条件放行 `-m mark --mark 0x20000/0x20000 -j RETURN`，致使 `auto_redirect: true` 与 `auto_redirect: false` 下的 `netd` 系统解析都会被错误豁免（上游 `sing-tun` 在 Root TUN 模式同样不豁免 `0x20000`）。

**Go 核心（`experimental/naraboxroot/`）**
- **重设计 `narabox-dns-v6blk` 放行与拦截逻辑**（`dns_config.go`、`dns_hijack.go`、`run.go`）：
  - `autoRedirectIPv6BlockMarksForOS` 保持与 `sing-tun` 一致的掩码计算（含 `tproxyMark`），但 mark 豁免仅保留 `outputMark`（`0x200000`）与 `resetMark`（`0x600000`），不再豁免 `inputMark`（`0x400000`）与 `tproxyMark`（`0x800000`）；
  - 双栈 `auto_redirect: true` 下新增 `-o <tunIface> -j RETURN`（紧随 `-o lo -j RETURN`）放行真正成功进入 TUN 或 TPROXY 到 `lo` 的 DNS 包；随后对 `-d fe80::/10` 以及仍停留在非 TUN 口的 `inputMark` 53 端口包统一执行 `REJECT`（UDP 返回 `icmp6-port-unreachable`，TCP 返回 `tcp-reset`）；
  - 全量移除 `narabox-dns-v6blk`、`narabox-dns-out`、`narabox-dns-mark` 中误伤 `netd` 的 `0x20000/0x20000` 豁免及无用常量 `androidSecureVPNMask`；
  - 非 `auto_redirect` 双栈模式（`dns4` 与 `dns6` 均有效）同步先安装 `linkLocalOnly` 的 `narabox-dns-v6blk` 并在 `setupIPv6Nat`/`setupExternalDnsMangle` 放行 `fe80::/10` 交由 `filter OUTPUT` 秒级 `REJECT`，避免 `fe80::1%wlan0` DNAT 后因 `oif=wlan0` 黑洞等待 5 秒超时。
- **单测扩展至 74 例**（`narabox_root_test.go`、`hardening_test.go`）：新增 `TestDualStackAutoRedirectRejectsLinkLocalAndFailedInputMarkWithoutNetdExemption`，并更新相关 mark 断言。

**本地验证与真机实测结果**
- Go：`gofmt` clean、`go vet ./cmd/sing-box/ ./experimental/naraboxroot/` 通过、`go test -race -count=1 ./experimental/naraboxroot/ ./cmd/sing-box/` 全部通过（74 例，25.491s）。
- 原生核心与 APK：`./clients/android/scripts/build_core.sh` 与 `:app:assembleOtherDebug :app:assembleOtherRelease` 构建成功（Release APK 34M，Debug APK 108M）。
- 真机验证（`adb install -r` 覆盖安装 Release APK，Android 17 / API 37）：`narabox-dns-v6blk` 规则立即生效并拦截 `fe80::1%wlan0:53`，`netd` 自动回退至 `192.168.1.1:53` 并被 `sing-box` 劫持；实测 `api.x.com` 返回 FakeIP `198.18.0.9` / `2001:2::a` 并经代理节点按域名直拨 `api.x.com:443` 成功建连，`www.baidu.com` 经 `dns_cn_doh` 返回国内真实 IP 与反向映射。

## 2026-12-28 — 第十九轮 Root TUN IPv6 `fe80::/10` DNS 逃逸、Android 10+ 缓存刷新与 `auto_redirect` 私有网段绕过修复

**Go 核心（`experimental/naraboxroot/`）**
- **堵住路由器 `fe80::/10` 链路本地 IPv6 DNS 逃逸与 Android 10+ 缓存未刷新**（`dns_hijack.go`）：
  - 移除 `narabox-dns-out`、`narabox-dns-v6blk`、`narabox-dns-mark` 等 53 端口专用链中对 `-d fe80::/10 -j RETURN` 的放行：国内 Wi-Fi 路由器普遍通过 IPv6 RDNSS 广播 `fe80::1` 作为主 DNS，且 Linux 内核不会将绑定 `wlan0` 作用域的 `fe80::` `OUTPUT` 套接字重路由至 `narabox` TUN，导致 `sing-tun` `auto_redirect` 拦不住链路本地 IPv6 DNS、`netd` 直接从路由器拿到 GFW 污染的 A/AAAA 记录而全程跳过 `hijack-dns` 与 FakeIP；
  - 双栈 `auto_redirect: true` 下自动安装仅针对 `-d fe80::/10` 53 端口的 `narabox-dns-v6blk` `REJECT` 规则（保留 `auto_redirect` 标记、`androidSecureVPNMask`、`appUID` 与排除 UID 豁免），促使 `netd` 立即回退至可被 `sing-tun` 劫持的全局 IPv6 或 IPv4 DNS 进入 `hijack-dns` / FakeIP；
  - 升级 `flushAndroidDnsCache()`：在保留 Android 6–9 `ndc resolver flushdefaultif` 的同时，通过 `netlink.RuleList` 零子进程提取活跃 Android `netId`（`>= 100`）并执行 `ndc resolver flushnet <netId>`，彻底清掉 Android 10–17 `netd` 启动前残留的污染 DNS 缓存。
- **单测扩展至 73 例**（`hardening_test.go`、`narabox_root_test.go`）：新增 `TestAutoRedirectDualStackBlocksLinkLocalIPv6DNSOnly`、`TestExtractAndroidNetIDsFromRules`。

**Android 客户端（`clients/android`）**
- **修复 `ROOT_TUN + auto_redirect` 下“绕过私有网络”注入 `route_exclude_address` 冲突与 `disable_cache` 提示**（`RuntimeTunInjector.kt`、`RuntimeTunInjectorTest.kt`、`values*/strings.xml`）：
  - `RuntimeTunInjector` 在 `ROOT_TUN` 且 `autoRedirect = true` 时开启 `bypassPrivateNetwork` 不再向 `tun.route_exclude_address` 注入 `10.0.0.0/8`、`172.16.0.0/12`、`192.168.0.0/16`、`fc00::/7`、`fe80::/10`（避免覆盖 TUN 自身网段 `172.19.0.1/30`/`fdfe:dcba:9876::1/126` 及与 `sing-tun` `auto_redirect` 路由表/NFQUEUE DNS 劫持冲突），改为在 `route.rules` 中 `sniff`/`hijack-dns` 之后插入规则级 `{ "ip_is_private": true, "action": "bypass" }`；VPN 模式与非 `auto_redirect` 路径保持原行为不变；
  - 明确强化 `tuning_dns_disable_cache_desc` 中英文提示，提醒用户仅短期排障使用以免触发节点域名解析风暴。

**本地验证与重编结果**
- Go：`gofmt` clean、`go vet ./cmd/sing-box/ ./experimental/naraboxroot/` 通过、`go test -race -count=1 ./experimental/naraboxroot/ ./cmd/sing-box/` 通过（73 例，26.299s）。
- 原生核心：`./clients/android/scripts/build_core.sh` 重编通过（`libbox.aar` 25M、`libbox-legacy.aar` 21M、`libboxcore.so` 5.8K，`narabox_run_root` 导出校验通过）。
- Android：`./gradlew :app:spotlessCheck :app:testOtherDebugUnitTest :app:assembleOtherDebug :app:assembleOtherRelease` 全部通过（20 类 177 例 0 失败）；Debug APK（`112,344,958` bytes / 107M）与 Release APK（`35,599,880` bytes / 34M，R8 + `lintVital` + 签名）全部构建成功。

## 2026-12-28 — 第十八轮 Android 诊断/隐私/订阅加固、路由出口卡片与全量重编

**Android 客户端（`clients/android`，零 Go 核心与 `libbox` 改动）**
- **日志 / 诊断脱敏与 Root 进程取消 / 失败去重**（`DiagnosticRedaction.kt`、`StreamingRootProcess.kt`、`RootFailureDeduplicator.kt`、`DebugInfoExporter.kt`、`RootDaemonController.kt`、`RootTunService.kt`、`BaseViewModel.kt`、`MainActivity.kt`）：
  - 新增 `DiagnosticRedaction`：统一对 URL、密码/Token/UUID/Bearer/Basic 凭据、`AGE-SECRET-KEY-*`/`tskey-*`/`ghp_*` 私钥、私有路径（`/data`/`/storage`/`/sdcard`/`/mnt`）、解析器冗长规则体与 SELinux `Loaded file context from:` 噪声脱敏；`logError()` 在 Release 隐藏原始堆栈仅记录脱敏摘要与异常类型，并接入 `DebugInfoExporter`（导出 `logcat.txt`/`dmesg.txt`/`service_logs.txt`/`debug_export.txt` 全量脱敏）、`RootDaemonController`、`RootTunService`、`BaseViewModel`、`MainActivity` 与 `EditProfileViewModel`；
  - 新增 `StreamingRootProcess`（`StreamingRootCommand` + 无锁 `StreamingProcessLifetime` + `runCancellableRootCommand`）：在独立 libsu shell 中通过 `printf '<marker>%s\n' "$$"; exec sh -c <quoted>` 兼容复合/后台命令并回传确切子 PID，协程取消时通过主 shell 发送 `kill -TERM` 避免同 shell 队列死锁，已接入 `RootDaemonController.start()`；
  - 新增 `RootFailureDeduplicator` 接入 `RootTunService`，按 `sessionId` 与 5s 脱敏指纹窗口去重失败告警，避免单次启动失败重复弹窗。
- **订阅更新并发锁、乐观提交与防误判**（`SubscriptionUpdateCoordinator.kt`、`HTTPClient.kt`、`UpdateProfileWork.kt`、`DashboardViewModel.kt`、`EditProfileViewModel.kt`）：
  - `HTTPClient` 新增按量订阅识别（`expire` 与响应头 `Date` 相差 `<= 30s` 归零为无限期防误判过期）、HTML 错误页快筛拦截（`validateNonHtmlPayload`）、代理路径有界 `gzip`/`deflate` 解压（上限 `64 MiB`）与压缩流异常自动 `Accept-Encoding: identity` 回退重试；
  - 新增 `SubscriptionUpdateCoordinator` 统一接管仪表盘、编辑页与 `UpdateProfileWork` 的远程更新：单配置 `Mutex` + 升序批量锁（`withProfilesLock`）、下载前后 `ProfileFetchIdentity` 乐观核对、定时任务锁内复核更新间隔（`isAutoUpdateStillDue` 防手动与定时并发双拉）、内容未变跳过写盘重载、带粘性 `restartRequired` 的合并重载及面向 WorkManager 的同步 `executeReloadNow()`（确保释放唤醒锁前完成重载）。
- **隐藏后台卡片、仪表盘路由面包屑 + ASN 出口卡片与内置轻量诊断**（`SettingsKey.kt`、`Settings.kt`、`AppSettingsScreen.kt`、`MainActivity.kt`、`ExitInfoClient.kt`、`RouteBreadcrumbs.kt`、`RouteExitCard.kt`、`DashboardViewModel.kt`、`DashboardCardRenderer.kt`、`DashboardScreen.kt`、`DashboardSettingsBottomSheet.kt`、`DiagnosticsViewModel.kt`、`DiagnosticsScreen.kt`、`ToolsScreen.kt`、`Navigation.kt`、`values*/strings.xml`）：
  - 应用设置新增“隐私 → 隐藏后台卡片”（`excludeFromRecents`），在 `MainActivity.onCreate()`、`onResume()` 及切换开关时即时同步 `AppTask.setExcludeFromRecents()`；
  - 新增仪表盘可排序/可关闭卡片 `CardGroup.RouteExit`（`RouteBreadcrumbs` 防环追踪主策略组至叶子节点，超 4 跳中间省略 `…` 可点击展开，显示 `tnum` 等宽延迟；`ExitInfoClient` 基于纯 Kotlin `kotlinx.serialization` 多源解析 GeoIP/ASN 并共享 60s 缓存与 IPv4/IPv6 隐私掩码，在 `NORMAL`/`ROOT_TUN` 运行态自动复用本地代理入站以观测真实代理出口）；
  - 工具页新增 `tools/diagnostics`（`DiagnosticsScreen`）：集成出口 IP & ASN 探测、本机 DNS 解析与 FakeIP 段自动识别（`198.18.0.0/15`、`2001:2::/48`、`fc00::/18`）、Google/Cloudflare/GitHub/Apple/Baidu 并行连通性测试与一键跳转 Google Play 服务 `GcmDiagnostics`。
- **单测扩展至 20 类 177 例**：新增 `DiagnosticRedactionTest.kt`、`StreamingRootProcessAndDedupTest.kt`、`SubscriptionUpdateCoordinatorTest.kt`、`RouteBreadcrumbsAndExitInfoTest.kt`。

**本地验证与重编结果**
- Android：`./gradlew :app:spotlessCheck :app:compileOtherDebugKotlin :app:compilePlayDebugKotlin :app:compileOtherLegacyDebugKotlin :app:testOtherDebugUnitTest :app:assembleOtherDebug :app:assembleOtherRelease` 全部通过（20 类 177 例 0 失败 0 跳过）；Debug APK（`144,516,471` bytes / 138M）与 Release APK（`NaraBox-1.15.0-beta.6-arm64-v8a.apk` / `universal.apk` `35,594,972` bytes / 34M，R8 + `lintVital` + 签名）全部构建成功。

## 2026-12-28 — 第十七轮 TUN 资源/性能优化、同类问题排查修复与全量重编

**Go 核心（`experimental/naraboxroot/`）**
- **TUN 重载/停止原子批量拆链与稳态高水位空闲堆回收**（`dns_hijack.go`、`sys.go`）：
  - `deleteChainFullyContext()` 在 `-S <chain>` 确认链存在且同目录具备 `*-restore` 时，新增 `buildIptablesDeleteChainScript()` 通过单次原子 `iptables-restore --noflush` 事务同时移除 `udp/53` + `tcp/53` 钩子跳转并执行 `-F` / `-X`，将活跃链拆链开销从 **8 次 subprocess fork 降至 2 次（降低 75%）**；遇 `ctx` 取消或 xtables 锁冲突立即返回 `false`，遇重复/历史无条件跳转则原子回滚并无缝回退至逐条删除循环；
  - `idleHeapTrimmer` 复用单元素 `[1]metrics.Sample` 消除每 10s 周期切片分配，并新增稳态低连接高水位回收阈值（`activeConnections <= 8`、`>= 32 MiB` 未归还空闲堆、`180s` 稳态冷却），在 Android 常驻推送长连接导致活跃连接数不归零时仍能及时向内核归还冗余堆页，降低 `lmkd` 杀后台风险，同时高吞吐突发期（`> 8` 连接）零额外 GC 开销。
- **单测扩展至 71 例**（`hardening_test.go`）：新增 `TestDeleteChainFullyUsesRestoreBatchAndFallsBackOnLegacyJump`、`TestIdleHeapTrimmerSteadyHighWaterReclaimsWithLongerCooldown`。

**Android 客户端（`clients/android`）**
- **TUN 启动/重载/清理热路径减负与线程池内存回收**（`ConfigCompiler.kt`、`RuntimeConfigHelper.kt`、`BoxService.kt`、`RootDaemonController.kt`、`ServiceTransitions.kt`）：
  - `CompileResult` 新增 `compiledObject: JsonObject?`，`RuntimeConfigHelper` 提供 `extractLocalProxyEndpoint(config: JsonObject)` 重载且字符串入口改为轻量关键字预检 + 单次 DOM 解析；`BoxService.compileForVpnOrNormal()` 与 `RuntimeConfigHelper.discoverActiveProfileRuleSetTags()` 直接复用 `compiledObject`，将大配置启动/重载时的全量 DOM 解析次数从 **3 次降至 1 次**；
  - `RootDaemonController` 将 `extractConfiguredRouteTables()` 与 `extractConfiguredRuleIndexes()` 合并为单次读盘 + 单次解析的 `extractConfiguredTunRouting()`，消除 `probeRunning()`/`stopInternal()` 对 `runtime-root.json` 的双倍读盘与解析开销；
  - `RootDaemonController.rpcExecutor` 与 `ServiceTransitions.probeExecutor` 改为命名守护有界 `ThreadPoolExecutor(0, 4, 15s, SynchronousQueue, CallerRunsPolicy)`，15 秒即释放空闲线程栈且不阻塞进程退出。
- **同类问题排查修复**（`ApplyServiceChangeNotifier.kt`、`BoxService.kt`、`RootTunService.kt`、`ServiceTransitions.kt`、`UpdateProfileWork.kt`、`OverrideImportHelper.kt`、`OverrideListScreen.kt`、`EditOverrideScreen.kt`、`ProfilesCard.kt`、`NewProfileViewModel.kt`、`ProfileImportHandler.kt`、`HTTPClient.kt`）：
  - `rememberApplyServiceChangeNotifier()` 改为 `rememberUpdatedState(serviceStatus)` + `ServiceTransitions.isAnyServiceStarted()`，修复所有异步 `ServiceTransitions.scope.launch` 回调在 `Starting -> Started` 窗口捕获过期 `serviceStatus` 静默丢弃重载通知的同类问题；
  - `UpdateProfileWork.computeNextScheduleTime()` 对 `lastUpdated <= 0L` 与历史过期时间钳制至 `>= now + 1m`，修复新建远程覆写开启自动更新向 WorkManager 传入 1970 年时间戳并立刻重复拉取的问题；URL 导入覆写通过 `OverrideDraft.fetchedAtMs` 初始化 `lastUpdated`；
  - `ProfilesCard`（多配置合并）、`NewProfileViewModel`（新建本地/远程配置）与 `ProfileImportHandler`（导入配置）同步替换原始 `checkConfig()` 为 `RuntimeConfigHelper.validateRemoteProfileContent()` 并统一改用 `writeTextAtomically()`，消除 YAML/JSONC/旧版 `stack: "gvisor"`/`"mixed"` 在新建/导入/合并路径被拒收的同类问题；
  - `HTTPClient.resolveLocalProxyEndpoint()` 在 `ROOT_TUN` 缺失本地代理入站时给出明确引导提示（开启“本地回环代理入站”或保存并重载服务）。
- **单测扩展至 16 类 160 例**：新增 `UpdateProfileWorkScheduleTest.kt`，扩充 `ConfigCompilerTest.kt`。

**本地验证与重编结果**
- Go：`gofmt` clean、`go vet ./cmd/sing-box/ ./experimental/naraboxroot/` 通过、`go test -race -count=1 ./experimental/naraboxroot/ ./cmd/sing-box/ ./route/...` 通过（`naraboxroot` 71 例，26.961s）、`go test -count=1 -ldflags "-checklinkname=0" ./experimental/libbox/` 通过；无 tag / 默认 tags / `android/arm64` / `darwin/arm64` / `windows/amd64` 全部编译通过。
- 原生核心：`./clients/android/scripts/build_core.sh` 重编通过（`libbox.aar` `26,144,393` bytes / 25M、`libbox-legacy.aar` `21,445,297` bytes / 21M、`libboxcore.so` `5,872` bytes / 5.8K，`narabox_run_root` 导出校验通过）。
- Android：`./gradlew :app:spotlessCheck :app:compileOtherDebugKotlin :app:compilePlayDebugKotlin :app:compileOtherLegacyDebugKotlin :app:testOtherDebugUnitTest :app:assembleOtherDebug :app:assembleOtherRelease` 全部通过（16 类 160 例 0 失败 0 跳过）；Debug APK（`144,516,471` bytes / 138M）与 Release APK（`NaraBox-1.15.0-beta.6-arm64-v8a.apk` / `universal.apk` `35,550,408` bytes / 34M，R8 + `lintVital` + 签名）全部构建成功。

## 2026-12-28 — 第十六轮全量自主审计实证 Bug 修复、按需本地回环代理、远程覆写自动更新与全量重编

**Go 核心（`experimental/naraboxroot/`）**
- **`baseDir` 属主同步与低 `iproute2_rule_index` 外部 DNS 成环防护**（`run.go`、`sys.go`、`dns_hijack.go`）：
  - 新增 `chownDirNoFollow()` 并在 `os.MkdirAll(absBaseDir, 0o755)` 后对非符号链接的 `baseDir` 执行 `lchown`（同步 `--uid`/`--gid`），避免由 Magisk 开机脚本或 CLI 首次建目录导致非 Root App 无法删除 `<filesDir>/root-tun/` 下的残留 socket/dirty 标记；
  - `addExternalDnsMarkGuard()` 在回退 legacy fwmark 守卫且 `iproute2_rule_index <= 2`（`r.rulePrio < 2 || ruleIndex <= r.rulePrio`）时改为返回明确错误并触发上层 `r.cleanup()` 回滚，杜绝放行无守卫的全局外部 DNS 路由导致自回环。
- **单测扩展至 69 例**（`hardening_test.go`）：新增 `TestChownDirNoFollowSkipsSymlinksAndAppliesToRealDir`、`TestExternalDnsLegacyGuardRejectsLowRuleIndexAndRollsBack`。
- **保持 `experimental/libbox/` 零新增改动**。

**Android 客户端（`clients/android`）**
- **服务生命周期、分应用权限与模式切换修复**（`PackageQueryManager.kt`、`ServiceTransitions.kt`、`ServiceSettingsScreen.kt`、`BoxService.kt`、`RootTunService.kt`、`ServiceConnection.kt`、`VPNService.kt`、`VpnPackagePolicy.kt`、`scripts/build_core.sh`）：
  - `PackageQueryManager.strategy` 在 `play` 渠道且 `Settings.runMode == ServiceMode.ROOT_TUN` 时自动切换为 `UserSelected(PACKAGE_QUERY_MODE_ROOT)`，修复 `ProfileOverrideScreen` 隐藏包查询方式选择器后 `play` 渠道 Root TUN 用户进入分应用管理页或扫描中国应用触发 `PrivilegedAccessRequiredException` 被锁死的问题；
  - `ServiceTransitions.isAnyServiceActive()` 直接读取 `RootTunService` / `BoxService` 的实时 `activeServiceStatus` `StateFlow`，`ServiceSettingsScreen.switchRunMode()` 在 12s Root 授权检查后改用该方法采样 `wasRunning`，修复旧逻辑按值捕获过期 Compose `serviceStatus` 参数的问题；
  - `BoxService.serviceReload0()` 纳入 `lifecycleMutex.withLock` 并在进锁后校验 `status.value == Status.Started`，消除重载与 `stopService()`/`closeCommandServer()` 并发操作 `commandServer` 的 JNI 竞态；
  - `RootTunService.onBind()` 进程冷恢复路径补齐 `Settings.dataStore.initialize()` 与 `Application.application.setupLibbox()`；
  - `ServiceConnection.disconnect()`（上游分叉点）在 `unbindService` 前先注销旧 `callback` 并清空 `service` 引用，防止三模式切换窗口残留旧服务回调串线；
  - `VPNService.openTun()` 在 Android < 13（API 23–32）记录 `usedFallbackInet4`，修复所有 `inet4Address` 非法触发 `172.19.0.1/30` 回退且 `inet4RouteRange` 为空时漏补 `0.0.0.0/0` 路由；
  - `VpnPackagePolicy.normalize()` 与 `resolve()` 支持传入 `currentUserId`（默认 `0`，运行时传 `Process.myUid() / 100_000`），兼容安装于工作空间/副用户的 VPN 模式；
  - `scripts/build_core.sh` 优先按用户显式传入的 `NDK_VERSION` 定位 `ANDROID_NDK_HOME`，避免 `libbox.aar` 与 `libboxcore.so` 混用不同版本 NDK。
- **ROOT_TUN 按需本地回环代理、远程订阅编译校验与远程覆写自动更新**（`RuntimeTunInjector.kt`、`RuntimeConfigHelper.kt`、`Settings.kt`、`SettingsKey.kt`、`OverrideItem.kt`、`ProfileDatabase.kt`、`ProfileManager.kt`、`OverrideManager.kt`、`UpdateProfileWork.kt`、`OverrideImportHelper.kt`、`OverrideListScreen.kt`、`EditOverrideScreen.kt`、`DashboardViewModel.kt`、`EditProfileViewModel.kt`、`ServiceSettingsScreen.kt`、`values*/strings.xml`）：
  - `RuntimeTunInjector` 在 `ROOT_TUN` 模式新增 `ensureLocalProxyInbound`（无未鉴权/无 TLS 的 `mixed`/`http` 入站时按需注入 `127.0.0.1:2080` `narabox-mixed-in`），并在 `ServiceSettingsScreen` 新增“本地回环代理入站”开关（`tun_root_local_proxy`）；当任意远程配置开启 `updateViaProxy` 或任意远程覆写开启 `updateViaProxy`/`autoUpdate` 时，`RootTunService` 与生效配置预览也会通过 `RuntimeConfigHelper.shouldEnsureRootLocalProxy()` 自动按需启用；同时更新 `update_via_proxy_desc`（中英双语）明确说明直连走 libbox 原生栈不含响应头、流量/到期解析依赖代理更新；
  - 新增 `RuntimeConfigHelper.validateRemoteProfileContent()` 替换 `DashboardViewModel`、`EditProfileViewModel`、`UpdateProfileWork` 中的原始 `checkConfig(content)`，快路径直检失败时自动经 `ConfigCompiler` 回退编译校验（兼容 YAML/JSONC、旧版 `stack: "gvisor"`/`"mixed"` 迁移与覆写依赖）；`UpdateProfileWork.doWork()` 入口补齐 `Settings.dataStore.initialize()`；
  - 补齐远程覆写自动更新与代理偏好持久化：`OverrideItem` 新增 `updateViaProxy` 列（`ProfileDatabase` 升级至 v5 + `MIGRATION_4_5` + 导出 `5.json`），`EditOverrideScreen` 开放 `autoUpdate` / `updateViaProxy` 开关，`OverrideListScreen` 展示自动更新徽标并在 `ROOT_TUN` 与 `NORMAL` 运行态均支持代理刷新回退，`OverrideManager` 变更自动触发 `UpdateProfileWork.reconfigureUpdater()` 接入每小时后台定时更新并在生效覆写变更时自动 `BoxService.reload()`。
- **配置管线与编辑器边界修复**（`RuntimeTunInjector.kt`、`ProfileMerger.kt`、`DeclarativePatcher.kt`、`JsOverrideEngine.kt`、`EditOverrideScreen.kt`、`values*/strings.xml`）：
  - `RuntimeTunInjector` 在 `ROOT_TUN` 非 `auto_redirect` 模式下将命中 Android 保留位（`0xE31FFFFF`）的 `route.default_mark` 清洗替换为 `0x04000000`；
  - `ProfileMerger` 修复 `services[].mesh_with` 覆写 `map` 的 bug、补齐 `cleanupDroppedGroupReferences()` 对 `inbounds`/`endpoints`/`http_clients`/`certificate_providers`/`services` 的悬空引用清理，并在副配置去重指纹中忽略会被剥离的副配置分组 `detour`；同时在合并对话框提示基准含节点分组会汇总全部合并节点；
  - `DeclarativePatcher` 在单 tag 合并 sing-box 1.15 多 tag 数组条目时保留同条目下其他 sibling tag；
  - `JsOverrideEngine.extractScriptOptions()` 同步注入 `deepMerge` 工具函数，修复顶层使用 `deepMerge` 的脚本在 `ScriptOptionsSheet` 丢失开关；
  - `EditOverrideScreen` 调试结果弹窗改为 40 行分块 `LazyColumn` 渲染并对复制按钮加入 `262_144` 字符 Binder 大小保护。
- **单测扩展至 15 类 157 例**：扩充 `RuntimeTunInjectorTest.kt`、`ProfileMergerTest.kt`、`DeclarativePatcherTest.kt`、`JsOverrideEngineTest.kt`、`VpnPackagePolicyTest.kt`、`OverrideImportHelperTest.kt`。

**本地验证与重编结果**
- Go：`gofmt` clean、`go vet ./cmd/sing-box/ ./experimental/naraboxroot/` 通过、`go test -race -count=1 ./experimental/naraboxroot/ ./cmd/sing-box/ ./route/...` 通过（`naraboxroot` 69 例，26.821s）、`go test -count=1 -ldflags "-checklinkname=0" ./experimental/libbox/` 通过；无 tag / 默认 tags / `android/arm64` / `darwin/arm64` / `windows/amd64` 全部编译通过。
- 原生核心：`./clients/android/scripts/build_core.sh` 重编通过（`libbox.aar` `26,145,584` bytes / 25M、`libbox-legacy.aar` `21,443,326` bytes / 21M、`libboxcore.so` `5,872` bytes / 5.8K，`narabox_run_root` 导出校验通过）。
- Android：`./gradlew :app:spotlessCheck :app:compileOtherDebugKotlin :app:compilePlayDebugKotlin :app:compileOtherLegacyDebugKotlin :app:testOtherDebugUnitTest :app:assembleOtherDebug :app:assembleOtherRelease` 全部通过（15 类 157 例 0 失败 0 跳过，中英文字符串占位符 0 差异）；Debug APK（`112,344,958` bytes / 107M）与 Release APK（`NaraBox-1.15.0-beta.6-arm64-v8a.apk` / `universal.apk` `35,547,492` bytes / 34M，R8 + `lintVital` + 签名）全部构建成功。

## 2026-12-27 — 第十五轮全量自主审计实证 Bug 修复、单测扩充与全量重编

**Go 核心（`experimental/naraboxroot/`）**
- **外部 `dns_address` 策略路由作用域化、UID 0 / `include_android_user` / Android VPN 豁免对齐与旧版 iptables 兼容**（`dns_hijack.go`、`dns_config.go`、`run.go`）：
  - 外部 `dns_address` 优先分配独立非保留 fwmark 位（如 `0x00200000`）并在 `mangle OUTPUT` 安装 `narabox-dns-mark` 链仅对命中劫持条件的 53 端口包打标，将 `prio ruleIndex-1` 规则限定为 `fwmark <dnsMark>/<dnsMark> to <dns>/32 lookup <tableIndex>`（持久化为 `inet_mark`/`inet6_mark`），消除绕过 `sing-tun` 分应用/接口排除、误劫持非 DNS 流量及 `default_mark == 0` 路由成环风险；`mangle` 不可用且 `default_mark != 0` 时回退 `fwmark goto` 守卫，`default_mark == 0` 时拒绝安装防成环；
  - `appendOwnerExcludeSteps()` 改为仅在非 `auto_redirect` 且无有效 `default_mark`（`0` 或命中 Android 保留位）时附加 `--uid-owner 0 -j RETURN` 兜底，避免与默认 `tunRootProcessPolicy = "include"` 冲突；
  - `parseRootDnsConfigForOS()` 镜像上游 `sing-tun/tun_rules.go` 纯算术展开 `include_android_user` 为补集 UID 排除区间（不再归类为 `unsupportedFilters`）；
  - Android 平台在 `narabox-dns-v6blk`、`narabox-dns-out`、`narabox-dns-mark` 中统一豁免 `androidSecureVPNMask`（`0x20000/0x20000`），对齐上游 `sing-tun`；
  - `runIptablesContext()` 与 `runIptablesRestoreContext()` 在 Android 6–8（iptables 1.4.20–1.6.1）遇到 `Bad argument`/`unknown option`/`Can't open 2` 时自动从 `-w 2` 依次回退至 `-w` 与无 `-w`；
  - `cleanupPersistedRulesFile()` 保留删除失败的历史规则行至 `uncleanedPersistedRules` 并由 `saveRulesFile()` 合并落盘，防止新启动覆盖丢失历史残留规则；`cleanupIPv6Nat()` 清理失败立即写入 `root-tun-dns.dirty` 并在存在未删规则时持久化规则文件；
  - `run.go` 调用 `runtimeDebug.SetMemoryLimit` 前钳制 `oomkiller.RuntimeMemoryLimit(effectiveOOMLimit)` 上限为 `math.MaxInt64`，防止极端参数溢出为负数。
- **单测扩展至 67 例**（`hardening_test.go`、`narabox_root_test.go`）：更新外部 DNS 与 `default_mark` UID 0 断言，新增 `TestIncludeAndroidUserAndAndroidSecureVPNMaskAndUID0Policy`、`TestLegacyIptablesAndRestoreFallbackFromWaitSeconds`、`TestSaveRulesFilePreservesUncleanedPersistedRulesAndCleanupIPv6NatWritesDirty`。

**Android 客户端（`clients/android`）**
- **服务切换竞态、生命周期串行化、快路径解析与前台恢复修复**（`ServiceSettingsScreen.kt`、`BoxService.kt`、`RootTunService.kt`、`RootDaemonController.kt`）：
  - `ServiceSettingsScreen.switchRunMode()` 在 12s Root 授权检查后重新采样 `wasRunning`，并在发出 `UiEvent.RequestStartService` / `BoxService.start()` 前提前调用 `ServiceTransitions.endModeSwitch()`（配合幂等标记），彻底修复切回 VPN 模式时被 `MainActivity.startService0()` 的 `isSwitchingMode` 守卫静默丢弃重启的竞态；`BoxService.start()` 同步补齐 `isSwitchingMode` 守卫；
  - `BoxService` 移植 `RootTunService` 的 `serviceSessionSeq`、`startJob.cancelAndJoin()`、`lifecycleMutex` 与 `ServiceTransitions.scope` 串行化停服机制，消除快速启停或模式切换时覆盖 `startedByUser`、抢占 `command.sock` 或误关新会话 TUN fd 的竞态；
  - `BoxService.compileForVpnOrNormal()` 在原生 `hasTunInbound(rawContent)` 抛异常（YAML 或含旧版 TUN 字段）时强制走 `ConfigCompiler` 编译标准化（修复 `NORMAL` 模式误跳过编译启动失败），并同步记录 `activeVpnLocalHttpProxy` 供 `HTTPClient.resolveLocalProxyEndpoint()` 在未启用 `platform.http_proxy` 时复用覆写注入的本地代理入站；
  - `RootTunService.onBind()` 恢复存活守护进程后尽力调用 `startForegroundService` 将自身提升为正式前台服务，防止 UI 解绑后被系统销毁并触发 30 秒 App-UID 看门狗断网；
  - `RootDaemonController.buildResidualCleanupScript()` 新增 `ipt_exec`/`restore_apply` 兼容 Android 6–8 `-w 2` 回退、纳入 `mangle/narabox-dns-mark` 与 `inet_mark`/`inet6_mark` 清理、`extract_singtun_del_rules` 跳过 `sing-box-*` 链内规则、`after_dump` 检查全部非零退出码（不再仅限 `rc=4`），并在删除 `pref 1` 规则前通过 `flush_pref1_tables` 清空其引用的自定义随机路由表。
- **配置管线、协程取消、并发写回与 UI 边界修复**（`RuntimeTunInjector.kt`、`ProfileMerger.kt`、`DeclarativePatcher.kt`、`RuntimeConfigHelper.kt`、`JsOverrideEngine.kt`、`YamlJsonCodec.kt`、`HTTPClient.kt`、`OverrideListScreen.kt`、`EditOverrideScreen.kt`、`DashboardViewModel.kt`、`EditProfileViewModel.kt`、`ProfileOverrideScreen.kt`、`Settings.kt`、`PerAppProxyScreen.kt`）：
  - `RuntimeTunInjector.applyRootBypassDirect()` 拒绝将 sing-box 1.15 参数化对象形式 `OutboundReference` 降级为内核 `bypass`，并将 `fallback_delay` 加入 `NON_BYPASSABLE_DIRECT_KEYS`；
  - `ProfileMerger` 修复空策略组回退不再塞入 `type: "block"`、`remapBaseReferences()` 补齐 `experimental.v2ray_api.stats.outbounds`、`fallbackTag == null` 时通过 `cleanupDroppedGroupReferences()` 全量清理 `route`/`dns`/`ntp`/`experimental` 悬空引用，并将传递式副配置内置出站改为两阶段先闭环再按叶节点逆序去重；
  - `DeclarativePatcher` 对 `headers`/`hosts`/`predefined`/`predefined_hosts`/`env`/`metadata` 等自由 Map 保留 `-end`/`-start`/`-force`/`!`/`+`/`-` 原始键名（且 `-key` 仅在值为 boolean/null 时作为删除指令），`combineArray()` 修复同数组后序重复 tag / `_delete: true` 覆盖前序项；
  - `RuntimeConfigHelper` 与 `EditOverrideScreen.runDebugTest()` 替换 `suspend` 路径内的 `runCatching` 以显式重抛 `CancellationException`；`JsOverrideEngine.executeScript()` 改为捕获 `Throwable` 防止 QuickJS 原生 `Error` 击穿进程；`YamlJsonCodec.anyToJsonElement()` 对非有限浮点（`.inf`/`.nan`）转字符串防止 `JsonEncodingException`；
  - `OverrideListScreen` URL 导入弹窗增加“通过代理更新”开关，且 `ROOT_TUN` 运行态下远程覆写刷新在直连网络错误时自动回退本地代理重试；
  - `DashboardViewModel` 与 `EditProfileViewModel` 更新远程配置写盘前按 `ProfileManager.get(profile.id)` 回读最新行，防止复活已删除配置或覆盖并发编辑；
  - `ProfileOverrideScreen` Shizuku 确认弹窗迁至 `ServiceTransitions.scope` 并串行化开关写入与托管扫描；`ServiceSettingsScreen` 网卡过滤仅校验当前激活模式集合、生效配置预览改为分块 `LazyColumn` 并防护剪贴板 Binder 大小限制；`Settings.resetNetworkTuning()` 不再误清已迁至服务页的 `tunStack`；`PerAppProxyScanner.scanAllChinaApps()` 在 `ROOT_TUN` 模式下补扫双开/工作空间中国应用；`EditOverrideScreen` 处理已删 `overrideId` 自动提示返回并开放 `remoteUrl` 编辑与校验。
- **经核查维持现状（符合设计规范）**：`HTTPClient.getWithHeaders(useProxy = false)` 遵循 `AI_AGENT_GUIDE.md` 5.2 节与 `update_via_proxy_desc` 文案约定继续走上游 libbox 原生 HTTP 栈（仅 `useProxy = true` 走本地代理并解析 `Subscription-Userinfo`）。
- **单测扩展至 15 类 153 例**：扩充 `RootDaemonControllerScriptTest.kt`、`RuntimeTunInjectorTest.kt`、`ProfileMergerTest.kt`、`DeclarativePatcherTest.kt`、`YamlJsonCodecTest.kt`、`JsOverrideEngineTest.kt`。

**本地验证与重编结果**
- Go：`gofmt` clean、`go vet ./cmd/sing-box/ ./experimental/naraboxroot/` 通过、`go test -race -count=1 ./experimental/naraboxroot/ ./cmd/sing-box/ ./route/...` 通过（`naraboxroot` 67 例，27.298s）、`go test -count=1 -ldflags "-checklinkname=0" ./experimental/libbox/` 通过；无 tag / 默认 tags / `android/arm64` / `darwin/arm64` / `windows/amd64` 全部编译通过。
- 原生核心：`./clients/android/scripts/build_core.sh` 重编通过（`libbox.aar` `26,159,411` bytes / 25M、`libbox-legacy.aar` `21,431,563` bytes / 21M、`libboxcore.so` `5,872` bytes / 5.8K，`narabox_run_root` 导出校验通过）。
- Android：`./gradlew :app:spotlessCheck :app:compileOtherDebugKotlin :app:compileOtherLegacyDebugKotlin :app:compilePlayDebugKotlin :app:testOtherDebugUnitTest :app:assembleOtherDebug :app:assembleOtherRelease` 全部通过（15 类 153 例 0 失败 0 跳过）；Debug APK（`144,518,182` bytes / 138M）与 Release APK（`NaraBox-1.15.0-beta.6-arm64-v8a.apk` / `universal.apk` `35,536,116` bytes / 34M，R8 + `lintVital` + 签名）全部构建成功。

## 2026-12-27 — 第十四轮全面自主审计实证 Bug 修复、单测扩充与全量重编

**Go 核心（`experimental/naraboxroot/`）**
- **清理健壮性与零 mark 语义修复**（`dns_hijack.go`、`dns_config.go`、`run.go`）：
  - `deleteChainFullyContext()` 对 `-F`/`-X` 返回的非缺失链错误（如 `Too many links`、`Device or resource busy`）置 `cleanOK = false`，避免误删 `root-tun-dns.dirty`；
  - `setupIPv6Block()` 在非超时/取消错误（如 xtables 锁冲突或顺序回退中途失败）时新增 `cleanupIPv6BlockOnSetupFailure()`，清理失败时置 `v6BlockDirty = true`、`initialCleanDone = false` 并写 `root-tun-dns.dirty`；
  - `parseRootDnsConfigForOS()` 在未配置 `route.default_mark` 时不再臆测回退 `0x04000000`（移除未用常量 `defaultRootTunMark`），当 `mark == 0` 时跳过 `-m mark --mark 0x0/0x0 -j RETURN`（避免误放行全部 DNS 流量）并打 Warn 仅依赖 `uid 0` 豁免。
- **单测扩展至 64 例**（`hardening_test.go`）：新增 `TestDeleteChainFullyFailsOnTooManyLinks`、`TestSetupIPv6BlockLockErrorMarksDirty`、`TestUnsetDefaultMarkOmitsZeroMarkRule`。

**Android 客户端（`clients/android`）**
- **FD 泄漏、Root 清理上限、生命周期竞态与网络监控修复**（`Files.kt`、`RootDaemonController.kt`、`RootTunService.kt`、`BoxService.kt`、`DefaultNetworkMonitor.kt`、`Application.kt`、`LibsuConfig.kt`、`RootClient.kt`、`RootPackageResolver.kt`、`VpnPackagePolicy.kt`、`UpdateProfileWork.kt`）：
  - `File.writeTextAtomically(..., ownerOnly = true)` 在 `finally` 中显式 `Os.close(ownerFd)`，修复 `FileOutputStream(FileDescriptor)` 不关闭原生 FD 导致的永久文件描述符泄漏；
  - `RootDaemonController.buildResidualCleanupScript()` 将 `ip rule del` 清理循环上限由 `32` 提高至 `1024`（覆盖多应用 UID 排除规则挂在同一 priority 的场景），并同步在 `clean_chain` 对 `-F`/`-X` 非缺失链错误置 `clean_rc=1`；
  - `RootDaemonController.start()` 新增 `onGenerationAssigned` 回调尽早同步 `activeLaunchGeneration`，`RootTunService.onDestroy()` 兜底回退当前非零代际，消除启动期 `onDestroy` 以 `expectedGeneration = null` 误杀新守护进程的竞态；
  - `BoxService` 补齐 `stopInProgress` 守卫防止 `onDestroy()` 提前把 `activeServiceStatus` 翻回 `Stopped`，并在 `serviceStop()` 中经 `synchronized(commandServerLock)` 读取 `commandServer`；
  - `DefaultNetworkMonitor` 增加 `deliveryLock` 串行化缓存更新与 `listener.use { updateDefaultInterface(...) }` 派发，消除并发切网乱序覆盖并污染去重缓存的问题；
  - `Application.setupLibbox()` 将 `syncCommandSocketPathFromState()` 移入 `setupAccess.withLock` 内、`setupCompleted = true` 之前，消除冷启动并发拨错 socket 竞态；
  - `LibsuConfig.ensure()` 改为 `synchronized(this)` 互斥初始化，消除并发创建未配置 `FLAG_MOUNT_MASTER` 主 Shell 的竞态；
  - `RootClient.bindService()` 所有 `resume`/`resumeWithException` 增加 `continuation.isActive` 守卫，防止远程服务重连二次 resume 崩溃；
  - `RootPackageResolver.parsePackageListOutput()` 过滤负 UID（如 `uid:-1`），并增加单调 `cacheGeneration` 防止 `invalidateCache()` 后被在途旧查询覆盖缓存；
  - `VpnPackagePolicy.normalize()`（及 `BoxService`/`RuntimeTunInjector` VPN 分支）忽略非 0 用户的 `#userId` 条目，避免双开/工作空间选择在 VPN 模式下错配至主用户；
  - `UpdateProfileWork.doWork()` 入口先调用 `Application.application.setupLibbox()`，写盘与更新前重查 `ProfileManager.get(profile.id)` 避免重建已删配置或覆盖并发编辑。
- **1.15 Schema 合并、覆写补丁与 TUN 注入修复**（`ProfileMerger.kt`、`DeclarativePatcher.kt`、`RuntimeTunInjector.kt`、`YamlJsonCodec.kt`、`OverrideManager.kt`、`ProfileManager.kt`）：
  - `ProfileMerger` 仅对 `services` 中 `type == "usbip-client"` 重映射顶层 `detour`（保护 `api`/`derp`/`ssm-api`/`usbip-server`/`hysteria-realm` 的 `ListenOptions.detour` 入站引用）；在 `profileIdx == 0` 结束后立即重映射 `baseBuiltInOutbounds`，使副配置内置出站去重基于最终 `detour` 比较；
  - `DeclarativePatcher` 将 `+key`/`key-start`/`key+`/`key-end` 统一改为 `asJsonArray(patchValue)` 避免 YAML 空块注入 `JsonNull`；`mergeTagKeyedArray()` 匹配并处理全部相交的多 tag 条目，消除 1.15 数组 tag `_delete`/`_replace` 残留重复项；
  - `RuntimeTunInjector` 从 `NON_BYPASSABLE_DIRECT_KEYS` 移除 `routing_mark`（`auto_redirect` 必定剥离 `routing_mark`，使带 `routing_mark` 的纯 `direct` 可正常升级为 `action: "bypass"`）；`dnsMode == "disabled"` 时不注入 `dns_address`（同步更新 `hasNonDefaultTuning()`）；在 `VPN`/`ROOT_TUN` 两种模式下强制 `stack == "system"` 均剥离 `multi_queue`；网卡过滤校验 `isValidInterfaceName()`；`default_mark` 仅对 `0x` 前缀做十六进制解析；`parsePrefixLength()` 拒绝前导零；修复 `::ffff:0.0.0.0/128` 路由前缀上限；
  - `YamlJsonCodec.jsonElementToAny()` 优先尝试 `toBigIntegerOrNull()` 保留超过 `Long.MAX_VALUE` 的整数精度；
  - `OverrideManager` 在 `readContent()` 捕获 `FileNotFoundException`，`delete()`/`update()` 以 DB 最新 `existing.path` 为准清理旧文件；`ProfileManager.callbacks` 增加 `synchronized(callbacks)` 保护。
- **Compose UI 与 ViewModel 健壮性修复**（`MainActivity.kt`、`ServiceSettingsScreen.kt`、`DashboardViewModel.kt`、`OverrideListScreen.kt`、`ScriptOptionsSheet.kt`、`ProfileOverrideScreen.kt`、`PerAppProxyScreen.kt`、`EditOverrideScreen.kt`、`EditProfileViewModel.kt`、`values*/strings.xml`）：
  - `MainActivity.startService0()` 增加 `ServiceTransitions.isSwitchingMode.value` 守卫并捕获 `RootClient.checkRootAvailable()` 异常；
  - `ServiceSettingsScreen` 切往 VPN 统一走 `GlobalEventBus.tryEmit(UiEvent.RequestStartService)` 避免 `VpnService.prepare()` 主线程未捕获异常；同步开机脚本期间禁用模式切换并在完成后复核 `Settings.runMode == ServiceMode.ROOT_TUN`；网卡过滤弹窗增加 `isValidInterfaceName()` 校验；本地化 `tun_mtu_invalid`（中英双语）；
  - `DashboardViewModel.applySelectedProfile()` 仅在确认停服完成（`ROOT_TUN` 走 `ServiceTransitions.stopEverything()`）后再发 `RequestStartService`；
  - `OverrideListScreen.reloadList()` 取消前序在途加载；`ScriptOptionsSheet` 将互斥锁与版本号提升至文件级按 `overrideId` 隔离并在失败时弹 Toast；`ProfileOverrideScreen` 串行化设置写入与扫描/重载；`PerAppProxyScreen` 为 `Settings.perAppProxyList` 写入增加互斥与最新版本守卫；`EditOverrideScreen` 在 ViewModel 记录 `savedOverrideId`/`savedSuccessfully` 防止保存中途旋转重复创建；`EditProfileViewModel` 同步 trim 后的 `customUserAgent` 至 UI 状态。
- **单测扩展至 15 类 147 例**：扩充 `RootPackageResolverTest.kt`、`VpnPackagePolicyTest.kt`、`RootDaemonControllerScriptTest.kt`、`DeclarativePatcherTest.kt`、`ProfileMergerTest.kt`、`RuntimeTunInjectorTest.kt`、`YamlJsonCodecTest.kt`。

**本地验证与重编结果**
- Go：`gofmt` clean、`go vet ./cmd/sing-box/ ./experimental/naraboxroot/` 通过、`go test -race -count=1 ./experimental/naraboxroot/ ./cmd/sing-box/` 通过（64 例，20.537s）、`go test -count=1 -ldflags "-checklinkname=0" ./experimental/libbox/` 通过；无 tag / 默认 tags / `android/arm64` 全部编译通过。
- 原生核心：`./clients/android/scripts/build_core.sh` 重编通过（`libbox.aar` `26,105,399` bytes / 25M、`libbox-legacy.aar` `21,433,756` bytes / 21M、`libboxcore.so` `5,872` bytes / 5.8K，`narabox_run_root` 导出校验通过）。
- Android：`./gradlew :app:spotlessCheck :app:compileOtherDebugKotlin :app:compileOtherLegacyDebugKotlin :app:compilePlayDebugKotlin :app:testOtherDebugUnitTest :app:assembleOtherDebug :app:assembleOtherRelease` 全部通过（15 类 147 例 0 失败 0 跳过）；Debug APK（`112,344,958` bytes / 107M）与 Release APK（`NaraBox-1.15.0-beta.6-arm64-v8a.apk` / `universal.apk` `35,521,712` bytes / 34M，R8 + `lintVital` + 签名）全部构建成功。

## 2026-12-27 — 第十三轮 TUN 性能/资源优化与同类问题深度修复、单测扩充及全量重编

**Go 核心（`experimental/naraboxroot/`）**
- **冷启动 / 清理链探测减负**（`dns_hijack.go`）：`deleteChainFullyContext()` 增设 `isIptablesMissingChainError()` 并先执行单次 `iptables -w 2 -t <table> -S <chain>` 探测；若链不存在则直接返回 `true`，将冷启动阶段 3 条自有链的探测开销由 15 次子进程 fork 降至 3 次（下降 80%）；遇 `ctx` 取消或 xtables 锁冲突立即短路返回 `false`。
- **补齐同类清理与锁冲突缺陷**（`dns_hijack.go`）：
  - `cleanupIPv6Nat()` 改为追踪 `netlinkRuleDel`/`netlinkRouteDel` 错误（仅忽略 `unix.ENOENT`/`unix.ESRCH`），保留删除失败的 IPv6 规则/路由，记录 Warn 并置 `v6NatTouched = true`、`v6NatDirty = true`、`initialCleanDone = false`；
  - `cleanup()` 在 `!cleanOK && len(r.addedRules) > 0` 时于写 `root-tun-dns.dirty` 前先调用 `r.saveRulesFile()`，确保安装中途失败且 netlink 删除受阻时仍将真实残留规则持久化给 Android 兜底清理；
  - `hasPersistedState()` 纳入 `root-tun-dns.rules.tmp`；`cleanupPersistedRulesFile()` 在文件非常规文件或 `Stat()` 失败时记录 Warn 并返回 `false`；
  - `applyChainSteps()` 顺序回退分支在 `-N` 遇到 `ctx.Err() != nil` 或 `isIptablesLockError(err)` 时立即返回错误，避免对已锁定表再触发一次 `-F` 超时等待。
- **单测扩展至 61 例**（`hardening_test.go`）：适配 `TestDeleteChainFullyRemovesUdpTcpAndLegacyJumps`（含首条 `-S` 探测），新增 `TestDeleteChainFullySkipsDeletesWhenChainMissing`、`TestCleanupIPv6NatRetainsFailedRulesAndPersistsMidSetupRules`、`TestApplyChainStepsAbortsOnFallbackNewChainLockError`。

**Android 客户端（`clients/android`）**
- **TUN 网络监控去重与自旋修复**（`DefaultNetworkMonitor.kt`，上游定制分叉点）：
  - 修复 `linkProperties.interfaceName == null` 时无 `Thread.sleep(100)` 的忙等自旋；
  - 缓存 `(lastNetwork, lastInterfaceName, lastInterfaceIndex)`（按 `listener` 重置），在 `onCapabilitiesChanged` 频繁触发但底层网卡与 `Network` 均未变更时跳过 `NetworkInterface.getByName()` 与冗余 JNI `updateDefaultInterface()` 调用，降低稳态 TUN CPU 与 Binder/JNI 开销。
- **Root 残留清理减负与竞态/边界加固**（`RootDaemonController.kt`、`ServiceNotification.kt`、`BoxService.kt`）：
  - `buildResidualCleanupScript()` 的 `clean_chain()` 同步先探测 `iptables -w 2 -t "$tbl" -S "$ch"`，链不存在时直接返回 0（跳过 4 次冗余 `-D`/`-F`/`-X` fork），exit 4 时置 `clean_rc=1` 并立即返回；
  - `RootDaemonController.reload()` 在释放 `operationMutex` 并完成 `setupLibbox()` 后复核 `!stopping.get() && launchGeneration.get() == generation`，防止滞后重载请求误拨新重启守护进程；提升 `WHITESPACE_REGEX` 复用并清理失败的开机脚本 `.tmp`；
  - `ServiceNotification` 将 `ACTION_SCREEN_OFF` 下的 `commandClient.disconnect()` 纳入 `synchronized(notificationBuilderLock)`，消除与 `ACTION_SCREEN_ON` 并发乱序；
  - `BoxService` 将 `fileDescriptor` 改为 `@Volatile` 并统一经 `closeFileDescriptor()` 释放；`serviceReload0()` 在读盘/编译异常分支与编译后均复核 `Stopping`/`Stopped` 状态，并在 `commandServerLock` 内读取 `commandServer`。
- **CIDR/端口严格校验、传递式内置出站保留与 UI/协程取消一致性修复**（`RuntimeTunInjector.kt`、`HTTPClient.kt`、`ProfileMerger.kt`、`OverrideListScreen.kt`、`ServiceSettingsScreen.kt`、`EditProfileContentViewModel.kt`、`DashboardViewModel.kt`、`EditProfileViewModel.kt`、`AppChangeReceiver.kt`）：
  - `RuntimeTunInjector` 通过 `parsePrefixLength()` 拒绝带符号/非数字前缀（如 `10.0.0.0/+24`、`0.0.0.0/+0`），`injectVpnHttpProxy()` 对齐校验 `port in 1..65535`；
  - `HTTPClient.resolveLocalProxyEndpoint()` 复用 `RuntimeConfigHelper.extractLocalProxyEndpoint()` 消除重复解析；
  - `ProfileMerger` 改用 `ArrayDeque` BFS 工作表传递式保留副配置链式自定义内置出站（如 `node -> direct-hop1 -> direct-hop2`），待闭包建完后再重映射内部 `detour`；
  - `OverrideListScreen` 远程刷新与 URL 导入均剥离 `\uFEFF` BOM 并拒绝 HTML 错误页；
  - `ServiceSettingsScreen` 监听 `Lifecycle.Event.ON_RESUME` 刷新 `tunStack`，避免在网络性能调优页重置后返回仍显示旧值；
  - `EditProfileContentViewModel`、`DashboardViewModel`、`EditProfileViewModel` 与 `AppChangeReceiver` 补齐显式重抛 `CancellationException`。
- **单测扩展至 15 类 137 例**：扩充 `RootDaemonControllerScriptTest.kt`（`-S` 跳过缺失链 POSIX `sh` 实测）、`ProfileMergerTest.kt`（链式内置出站传递保留）、`RuntimeTunInjectorTest.kt`（带符号前缀拒绝与端口边界校验）。

**本地验证与重编结果**
- Go：`gofmt` clean、`go vet ./experimental/naraboxroot/... ./cmd/sing-box/...` 通过、`go test -race -count=1 ./experimental/naraboxroot/` 通过（61 例，19.924s）、`TestSetCommandSocketPathOverride` 通过；无 tag / 默认 tags / `android/arm64` / `darwin/arm64` / `windows/amd64` 全部编译通过。
- 原生核心：`./clients/android/scripts/build_core.sh` 重编通过（`libbox.aar` `26,103,771` bytes / 25M、`libbox-legacy.aar` `21,464,956` bytes / 21M、`libboxcore.so` `5,872` bytes / 5.8K，`narabox_run_root` 导出校验通过）。
- Android：`./gradlew :app:spotlessApply :app:spotlessCheck :app:compileOtherDebugKotlin :app:compileOtherLegacyDebugKotlin :app:compilePlayDebugKotlin :app:testOtherDebugUnitTest :app:assembleOtherDebug :app:assembleOtherRelease` 一次通过（15 类 137 例 0 失败 0 跳过）；Debug APK（`144,502,662` bytes / 138M）与 Release APK（`NaraBox-1.15.0-beta.6-arm64-v8a.apk` / `universal.apk` `35,514,896` bytes / 34M，R8 + `lintVital` + 签名）全部构建成功。

## 2026-12-26 — 第十二轮全面审计实证 bug 修复、单测扩充与全量重编

**Go 核心（`experimental/naraboxroot/`）**
- **修复 `cgo_export_android.go` 负 `argc` 导致 `make` panic**：将 `args := make([]string, 0, len(rawArgs)-1)` 移入 `if argc > 1 && argv != nil` 分支内，避免异常传入 `argc <= 0` 时直接 panic。
- **xtables 锁冲突短路与 netlink 清理错误跟踪**（`dns_hijack.go`、`service.go`、`run.go`）：
  - `applyChainSteps()` 遇到 `isIptablesLockError(err)` 时立即返回错误，跳过冗余 `deleteChainFully`（由上层 `r.cleanup()` 统一清理，避免继续探测锁定的 xtables 表）；
  - `deleteChainFullyContext()` 在 `ctx.Err() != nil` 或 `isIptablesLockError(err)` 时立即返回 `false` 短路，不再继续执行后续 `-D`/`-F`/`-X` 调用；
  - `cleanup()` 改为逐条跟踪 `netlinkRuleDel`/`netlinkRouteDel` 错误（仅忽略 `unix.ENOENT` 与 `unix.ESRCH`），保留删除失败条目并置 `cleanOK = false` 与 Warn 日志；
  - `cleanupPersistedRulesFile()` 返回 `bool`（通过 `deleteRuleLoop` 检查 `ENOENT`/`ESRCH`、记录真实错误与 32 轮上限、并校验 `scanner.Err()`），`cleanup()` 在其返回 `false` 时置 `cleanOK = false` 以保留 `root-tun-dns.rules` 与 `root-tun-dns.dirty`；
  - 新增 `hasPersistedState()` 与 `cleanupDnsHijackIfNeeded()`，`run.go` 启动失败路径 `failCleanup()` 改调 `cleanupDnsHijackIfNeeded()`，在未调用 `setupDnsHijack` 但存在上次崩溃残留文件时仍执行清理。
- **单测扩展至 58 例**（`hardening_test.go`）：强化 `TestApplyChainStepsAbortsOnRestoreLockOrFailedCleanup`（断言 restore exit 4 时 `iptLog` 为空、回退锁失败仅执行 1 次调用），新增 `TestCleanupPreservesRulesOnNetlinkErrorAndCleansPersistedStateWhenUnattempted`。

**Android 客户端（`clients/android`）**
- **服务切换超时对齐与返回值传递**（`ServiceTransitions.kt`、`MainActivity.kt`、`ServiceSettingsScreen.kt`）：
  - 新增 `STOP_EVERYTHING_TIMEOUT_MS = 40_000L`（替换原 `15_000L`，覆盖完整停服与残留清理链路耗时），`prepareForSwitch()`、`stopEverything()`、`prepareNonRootStartLocked()` 改为返回 `Boolean` 表示是否按时完成清理；
  - `MainActivity.restartServiceForApplyChange()` 改用默认 `40_000L`；`ServiceSettingsScreen.switchRunMode()` 在 `!prepareForSwitch(wasRunning)` 时中断切换并提示。
- **Root 残留清理脚本 subshell 退出码丢失与规则文件有界重试修复**（`RootDaemonController.kt`）：
  - `clean_singtun_iptables` 回退逐条删除循环由管道 `printf ... | while` 改为 heredoc `while ... done <<EOF`，避免 `clean_rc=1` 在子 shell 中丢失；`after_dump` 复核同步检查 `extract_singtun_del_rules` 为空；
  - 新增 `del_persisted_rule()`（32 轮上限并识别 `Operation not permitted`/`Permission denied`/`Device or resource busy`），`cleanup_rules_file` 对 `inet`/`inet6`/`inet_goto`/`inet6_goto`/`inet_nop`/`inet6_nop` 全量调用，仅在 `rf_clean == 1 && clean_rc == 0` 时删除规则文件与临时/历史文件；调整 `$sharedCleanScript` 先于 `cleanup_rules_file` 执行。
- **仅代理模式（`NORMAL`）本地代理探测、旧 API 路由兜底与通知竞态修复**（`BoxService.kt`、`RuntimeConfigHelper.kt`、`HTTPClient.kt`、`VPNService.kt`、`ServiceNotification.kt`）：
  - `BoxService` 新增 `@Volatile var activeNormalHttpProxy: Pair<String, Int>?`（在 `compileForVpnOrNormal` 通过 `RuntimeConfigHelper.extractLocalProxyEndpoint()` 记录无鉴权、无 TLS 的 `mixed`/`http` 入站，停服/失败/非 VPN `onDestroy` 时清零），`HTTPClient.resolveLocalProxyEndpoint()` 在 `ServiceMode.NORMAL` 下复用该地址；`BoxService.serviceReload()` 在 `Stopping`/`Stopped` 态下不再误触 `stopAndAlert`；
  - `VPNService` 在 API 24–32 旧版路由分支下，当 `addedInet4`/`addedInet6` 来自地址回退且 `inet*RouteRange` 为空时同样补插 `0.0.0.0/0`/`::/0`；
  - `ServiceNotification` 将 `service.startForeground()` 移入 `synchronized(notificationBuilderLock)` 内，防止与 `close()` 并发竞态。
- **原子文件权限与覆写持久化安全加固**（`Files.kt`、`OverrideManager.kt`、`OverrideListScreen.kt`、`ScriptOptionsSheet.kt`）：
  - `File.writeTextAtomically(ownerOnly = true)` 改用 `UUID.randomUUID()` 临时名并优先通过 `Os.open(..., O_CREAT or O_EXCL or O_WRONLY, 0600)` 原子设权（JVM 单测 stub 异常时回退 `createNewFile` + `setReadable`/`setWritable`）；
  - `OverrideManager.delete()` 与 `deleteByScopeProfileIds()` 改为先删 DB 行（`res > 0`）再删磁盘文件；`update(item)` 在扩展名变更且 `renameTo` 失败时回退为原子写入新文件并删除旧文件；
  - `OverrideListScreen` 为远程更新增加 per-item `refreshingIds` 并发锁与进度指示器，拒绝 `<!doctype html`/`<html` 错误页并在写回前用 `YamlJsonCodec.parseConfigToJsonObject()` 预校验 YAML/JSON；
  - `ScriptOptionsSheet` 打开时重载最新 DB 行 `OverrideManager.get(item.id) ?: item`，并以 `OverrideManager.update(...) > 0` 判定保存成功。
- **有序地址列表、纯数字 IP/CIDR 校验、多 tag 合并与副配置去重修复**（`SettingsKey.kt`、`Settings.kt`、`RuntimeConfigHelper.kt`、`RuntimeTunInjector.kt`、`DeclarativePatcher.kt`、`ProfileMerger.kt`）：
  - 新增 `TUN_ADDRESSES_ORDERED`、`TUN_DNS_ADDRESSES_ORDERED`、`TUN_ROUTE_ADDRESSES_ORDERED`、`TUN_ROUTE_EXCLUDE_ADDRESSES_ORDERED`（`\n` 分隔保留顺序，兼容旧 `stringSet.sorted()` 回退并双写）；
  - `RuntimeTunInjector` 以纯 Kotlin 严格数字解析器（`parseIpv4Bytes`/`parseIpv6Bytes`/`parseNumericIpBytes`）取代 `InetAddress.getByName`（杜绝主线程 DNS 解析与前导零 IPv4 八位组），新增字节级 `isMappedIpv4`/`isLoopbackBytes`/`isUnspecifiedBytes` 及公开的 `isValidDnsAddress`/`isValidRouteAddress`/`isValidRouteExcludeAddress`，并在 `inject()` 对路由集合去重；
  - `DeclarativePatcher.mergeTagKeyedArray()` 改用 `extractTagKeys()` 集合交集匹配，与 `combineArray()` 的 sing-box 1.15 多 tag 数组语义一致；
  - `ProfileMerger` 新增 `canonicalWithoutTag()`，在 `fingerprint()` 中递归解析 `detour`、`http_client.detour` 与 `realm.http_client.detour`（含 `profileBuiltInByTag`），并在副配置自定义内置出站与同名已有内置出站配置不同时克隆重映射。
- **UI 状态、协程取消与渠道一致性修复**（`EditProfileViewModel.kt`、`ProfileOverrideScreen.kt`、`ServiceSettingsScreen.kt`、`EditOverrideScreen.kt`、`RuntimeConfigHelper.kt`、`values*/strings.xml`）：
  - `EditProfileViewModel` 全部 `catch (e: Exception)` 显式重抛 `CancellationException`；
  - `ProfileOverrideScreen` 在 `ROOT_TUN` 下禁用 Shizuku 门控（`play` 渠道不再误关分应用代理），`scanAndSaveManagedList` 迁至 `ServiceTransitions.scope` 并增加 `isScanning` 防重入与完整异常捕获，`autoRedirect` 开关增加 `isCheckingAutoRedirectRoot` 防重入守卫；
  - `ServiceSettingsScreen` 使用有序地址与严格校验器，为生效配置预览增加 `previewRequestSeq`（`AtomicLong`）防止旧请求覆盖新结果，空网卡筛选自动回退 `IFACE_FILTER_ALL`，接管与绕过规则集重叠时通过本地化 `R.string.tun_rule_set_overlap` 提示；
  - `RuntimeConfigHelper.discoverActiveProfileRuleSetTags()` 透传 `runMode = Settings.runMode`；`compileEffectivePreview()` 与 `EditOverrideScreen.runDebugTest()` 改为尽力而为 `RootPackageResolver.resolveUids()` 而非强依赖 Root 授权的 `resolveUidsForStart()`。
- **单测扩展至 15 类 134 例**：扩充 `RootDaemonControllerScriptTest.kt`、`DeclarativePatcherTest.kt`、`ProfileMergerTest.kt`、`RuntimeTunInjectorTest.kt`。
- **经核实非 bug / 维持现状**：`applyRootBypassDirect` 保留 `outbound` 与 `action: "bypass"`（上游 `BypassOptions.Outbound`）、`addExternalDnsMarkGuard` 在 `auto_route: true` 跳至 `ruleIndex + 10`（对齐 `sing-tun/tun_linux.go`）、`applyRootUidPolicy` 同时输出 `include_uid`/`exclude_uid`、`openconnect` 移除 `tcp_keep_alive_enabled`（既有单测与规范要求）、`NetworkTuningScreen` 联动 `systemProxyEnabled`、`OverrideItem` 暂无 `updateViaProxy` 列（避免改动 Room schema v4）。

**本地验证与重编结果**
- Go：`gofmt` clean、`go vet ./experimental/naraboxroot/... ./cmd/sing-box/...` 通过、`go test -race -count=1 ./experimental/naraboxroot/` 通过（58 例）、`TestSetCommandSocketPathOverride` 通过；无 tag / 默认 tags / `android/arm64` / `darwin/arm64` / `windows/amd64` 编译通过。
- 原生核心：`./clients/android/scripts/build_core.sh` 重编通过（`libbox.aar` `26,151,019` bytes / 25M、`libbox-legacy.aar` `21,413,191` bytes / 21M、`libboxcore.so` `5,872` bytes / 5.8K）。
- Android：`./gradlew :app:spotlessApply :app:spotlessCheck :app:compileOtherDebugKotlin :app:compileOtherLegacyDebugKotlin :app:compilePlayDebugKotlin :app:testOtherDebugUnitTest` 通过（15 类 134 例 0 失败）；`strings.xml` 占位符对称与清理脚本 `sh -n` 校验通过；Debug APK（`112,344,958` bytes / 108M）与 Release APK（`NaraBox-1.15.0-beta.6-arm64-v8a.apk` / `universal.apk` `35,512,528` bytes / 34M，R8 + 签名）全部构建成功。

## 2026-12-26 — 服务设置界面精简与 TUN 接口/网段、DNS 进阶调优及日志级别补全

**Android 客户端（`clients/android`）**
- **服务设置界面精简**（`ServiceSettingsScreen.kt`、`values*/strings.xml`）：
  - 移除列表底部重复的「查看生效配置」条目，仅保留顶栏右上角 `<>` 快捷入口；
  - 简化运行模式与各 TUN/Root 选项副标题文案，列表未设置时统一显示简洁状态（「跟随配置」/「未设置」/「自动」），示例提示移至编辑弹窗占位符，避免多行折行。
- **新增 TUN 接口名与虚拟网段、核心日志级别覆盖、DNS 高级调优补全**（`SettingsKey.kt`、`Settings.kt`、`RuntimeTunInjector.kt`、`RuntimeConfigHelper.kt`、`ServiceSettingsScreen.kt`、`NetworkTuningScreen.kt`）：
  - Root TUN 支持自定义 `tun.interface_name`（校验 1–15 位合法 Linux 网卡名，VPN 模式自动忽略）；VPN 与 Root TUN 均支持自定义 `tun.address`（CIDR 与合法单播校验，联动 IPv6 过滤与默认回退）；
  - 全模式（VPN / Root TUN / NORMAL）支持核心日志级别覆盖（`log.level`：`trace`/`debug`/`info`/`warn`/`error` 或 `log.disabled: true`）；
  - 「网络性能调优 → DNS」新增 `dns.disable_cache`（与 `dns.optimistic` 双向互斥防止 sing-box 启动冲突）、`experimental.cache_file.store_fakeip`、`dns.reverse_mapping` 与 `dns.client_subnet`（ECS，支持 IP/CIDR 校验），全部纳入一键重置；
  - 说明：`tun.exclude_mptcp` 经核查 `sing-tun/redirect_linux.go`（Android 恒为 `useNFTables = false` 且 `ExcludeMPTCP && !useNFTables` 必然返回 `exclude_mptcp requires nftables`），为避免启用即崩溃，明确未在 Android 客户端暴露。
- **单测扩展至 15 类 130 例**（`RuntimeTunInjectorTest.kt`）：新增 `interface_name` / `address` / DNS 进阶调优 / `disable_cache` 与 `optimistic` 互斥 / `log.level` 与 `log.disabled` 覆盖及合法性校验单测。

**本地验证与重编结果**
- Android：`./gradlew :app:spotlessApply :app:spotlessCheck :app:compileOtherDebugKotlin :app:testOtherDebugUnitTest` 通过（15 类 130 例 0 失败）；`./gradlew :app:assembleOtherDebug`（`144,497,528` bytes，138M）与 `./gradlew :app:assembleOtherRelease`（`NaraBox-1.15.0-beta.6-arm64-v8a.apk` / `universal.apk` `35,505,236` bytes，34M，R8 混淆与签名 + `lintVital`）全部成功。

## 2026-12-26 — 服务设置 P0 可配置项补全、候选自动发现与生效配置预览

**Android 客户端（`clients/android`）**
- **补全“仅代理模式（No TUN / `ServiceMode.NORMAL`）”**（`ServiceSettingsScreen.kt`、`RuntimeTunInjector.kt`、`BoxService.kt`、`ProfileOverrideScreen.kt`、`NetworkTuningScreen.kt`）：
  - 在「服务 → 运行模式」新增第三单选项「仅代理模式（无 TUN）」，并在 `NORMAL` 模式下自动隐藏不相关的 TUN / VPN / 分应用选项；
  - `RuntimeTunInjector` 在 `ServiceMode.NORMAL` 下自动剥离配置中的 `tun` 入站（避免 `ProxyService` 调 `openTun()` 报错）；若剥离后已无本地代理入站，则自动补充 `127.0.0.1:2080` `mixed` 入站，对原本无 `tun` 入站的配置保持原样不侵入；`BoxService` 快路径同步检测 `rawHasTun`。
- **补全 TUN DNS 模式、自定义 DNS 地址与自定义路由网段**（`SettingsKey.kt`、`Settings.kt`、`RuntimeTunInjector.kt`、`ServiceSettingsScreen.kt`）：
  - 在「TUN 与网络」新增 `tun.dns_mode`（跟随配置 / 劫持 / 原生 / 关闭）、自定义 `tun.dns_address`（带 IP 合法性校验与 IPv6 开关联动过滤）、自定义绕过网段 `tun.route_exclude_address` 与自定义接管网段 `tun.route_address`（带 CIDR 合法性校验与 loopback/IPv6 过滤）。
- **Root 进程独立策略（UID 0）、空白名单防呆与网卡/规则集候选自动发现**（`RuntimeTunInjector.kt`、`RuntimeConfigHelper.kt`、`ServiceSettingsScreen.kt`）：
  - 新增 `tunRootProcessPolicy`（`include` 接管 Root [默认] / `default` 跟随应用与配置 / `exclude` 绕过 Root），彻底解耦此前白名单硬编码强加 UID `0` 的限制，并为“空白名单”场景注入 `exclude_uid_range: ["0:4294967294"]` 防止误退化为全量代理；
  - 升级「热点接口」为三态「网络接口筛选」（跟随配置 / 包含 `include_interface` / 排除 `exclude_interface`，向后兼容历史 `tunSharedInterfaces`），弹窗内自动列出设备真实网卡供勾选；
  - 升级「绕过规则集（`route_exclude_address_set`）」并新增「仅接管规则集（`route_address_set`）」，弹窗内自动解析当前配置（含覆写与 1.15 多 tag 数组）的 `rule_set` 标签供复选。
- **统一配置构建助手与只读生效配置预览**（`RuntimeConfigHelper.kt`、`BoxService.kt`、`RootTunService.kt`、`EditOverrideScreen.kt`、`ServiceSettingsScreen.kt`）：
  - 新增 `RuntimeConfigHelper` 统一构造 `RuntimeTunParams`，消除三处调用方字段漂移；
  - 在「服务」页顶栏与列表增加「查看生效配置」入口，一键编译并校验当前配置叠加覆写与服务设置后的最终格式化 JSON（支持选中与复制）。
- **单测扩展至 15 类 129 例**（`RuntimeTunInjectorTest.kt`）：新增 4 组覆盖 `NORMAL` 剥离 TUN / 回退 `mixed`、`dns_mode`/`dns_address`/CIDR 注入与校验、Root UID 0 策略与空白名单防呆、以及 `exclude_interface`/`route_address_set`/多 tag `rule_set` 提取的单测。

**本地验证与重编结果**
- Android：`./gradlew :app:spotlessApply :app:spotlessCheck :app:compileOtherDebugKotlin :app:testOtherDebugUnitTest` 通过（15 类 129 例 0 失败）；`./gradlew :app:assembleOtherDebug`（`144,497,528` bytes，138M）与 `./gradlew :app:assembleOtherRelease`（`NaraBox-1.15.0-beta.6-arm64-v8a.apk` / `universal.apk` `35,491,072` bytes，34M，R8 混淆与签名 + `lintVital`）全部成功。

## 2026-12-26 — 第十一轮深度审计实证 bug 全量修复、单测扩充与全量重编

**Go 核心（`experimental/naraboxroot/`）**
- **修复外部 `dns_address` `fwmark goto` 豁免规则仍落回 TUN 或缺少目标锚点失效**（`dns_config.go`、`dns_hijack.go`）：
  - `rootDnsConfig` 新增 `autoRoute bool`（来自 `inb.AutoRoute`）；
  - `addExternalDnsMarkGuard()` 当 `auto_route: true` 时将 `goto` 目标优先级设为 `ruleIndex + 10`（对齐上游 `sing-tun/tun_linux.go` 的 `nopPriority = ruleIndex + 10`），彻底跳过 `sing-tun` 的整个 TUN 路由规则段，避免已标记出站 DNS 流量在到达 `ruleIndex` 后再次被 TUN `auto_route` 捕获回环；
  - 当 `auto_route: false`（显式 `dns_mode: "hijack"` 且无 `sing-tun` 的 `nop` 锚点）时，在 `ruleIndex` 显式安装一条 `FR_ACT_NOP` 锚点规则供 `FR_ACT_GOTO` 跳转命中（否则 Linux `fib_rules_lookup` 找不到目标规则而退回执行 `rulePrio`），并持久化为 `inet_nop`/`inet6_nop` 由 `cleanupPersistedRulesFile()` 与 Android 侧同步清理。
- **修复 `cleanup()` 清理失败后删除持久化规则文件导致残留被漏清，并消除 `applyChainSteps()` 取消时重复清理**（`dns_hijack.go`）：
  - `cleanup()` 仅在 `cleanOK == true` 时删除 `root-tun-dns.rules` 与 `root-tun-dns.dirty`；若因超时或 xtables 锁争用清理未完成，则保留 `root-tun-dns.rules` 并通过 `writeRegularFileNoFollow` 写入 `root-tun-dns.dirty` 标记，确保 Android `RootDaemonController` 在守护进程 `SIGTERM` 退出后仍执行残留清理而非误判完全干净；
  - `applyChainSteps()` 在 `ctx.Err() != nil` 提前返回时不再重复调用 `deleteChainFully`（由上层 `r.cleanup()` 统一清理）。
- **消除 `go test -race` 并发 `flock` + `exec.Command` fork 竞态并扩充单测至 57 例**（`hardening_test.go`、`narabox_root_test.go`）：
  - 移除两份测试文件中全部 16 处 `t.Parallel()`，根治实测 `go test -race -count=1 ./experimental/naraboxroot/` 下 `TestAcquireInstanceLockRejectsSecondInstance` 因并发子进程 fork 继承 fd 触发 `EWOULDBLOCK` 的真失败；
  - 更新 `TestExternalDnsAddressInstallsFwmarkGuardAndRespectsLowRuleIndex`（覆盖 `auto_route: true` 跳至 `ruleIndex + 10` 与 `auto_route: false` 安装 `FR_ACT_NOP` / `inet_nop` 持久化），新增 `TestCleanupPreservesRulesFileAndWritesDirtyMarkerOnLockFailure`。

**Android 客户端（`clients/android`）**
- **Root 残留规则全范围清理与清理失败标记联动**（`RootDaemonController.kt`）：
  - 将 `root-tun-dns.dirty` 纳入 `hasNaraboxLeftoverArtifacts()`、`probeRunning()` 与 `stopInternal()`（仅在清理成功后删除），闭合 Go 守护进程退服清理失败到 Android 侧接力清理的链路；
  - 新增 `extractConfiguredRuleIndexes()`、`parseSharedDirtyRuleIndexes()`，扩展 `formatSharedDirtyMarker()` 兼容追加 `rule:<idx>` 标记；`buildResidualCleanupScript()` 在清理 `sing-tun` 残留时覆盖 `[ruleStart, ruleStart + 10]`（默认 `9000..9010` 及自定义 `iproute2_rule_index`）的全部 IPv4/IPv6 策略规则（含 `strict_route` `unreachable`、UID/iif `goto`、`nop`），且 `cleanup_rules_file()` 同步清理 `inet_nop`/`inet6_nop`；
  - 暴露 `isSyncingBootScript: StateFlow<Boolean>` 供设置页实时感知同步状态。
- **修复 `RootTunService` / `BoxService` 停服协程被 `onDestroy()` 取消与启动窗口竞态**（`RootTunService.kt`、`BoxService.kt`）：
  - `RootTunService.stopService()` 将停服逻辑迁移至应用级 `ServiceTransitions.scope` 并增加 `stopInProgress: AtomicBoolean` 守卫，防止系统提前调用 `onDestroy()` 取消 `serviceScope` 导致 `RootDaemonController.stop()` 半途终止及 `activeServiceStatus` 卡死；
  - `BoxService.startService()` 在 `compileForVpnOrNormal()` 之后复核 `status.value == Status.Starting`，在 `commandServerLock` 内先绑定 `commandServer` 再启动 `DefaultNetworkMonitor.start()`，且在 `startOrReloadService` 期间已被停服/正在停服时不再误走 `stopAndAlert()`。
- **sing-box 1.15 Schema 覆盖、配置合并与覆写补丁加固**（`RuntimeTunInjector.kt`、`ProfileMerger.kt`、`DeclarativePatcher.kt`）：
  - `RuntimeTunInjector`：`applyDialerOptions()` `"disabled"` 分支同步移除 `tcp_keep_alive_enabled`（避免 `openconnect` 校验冲突）；`stripRoutingMarks()` 补全 1.15 `outbounds[].realm.http_client.routing_mark`（`hysteria2`）；`applyRootBypassDirect()` 跳过含 `NON_BYPASSABLE_RULE_KEYS`（`override_address`/`override_port`/`network_strategy`/`fallback_delay`/`udp_disable_domain_unmapping`/`udp_connect`/`udp_timeout`/`tls_fragment`/`tls_record_fragment`/`tls_fragment_fallback_delay`/`tls_spoof`/`tls_spoof_method`）的路由规则，防止降级为内核 `bypass` 丢失规则动作语义；
  - `ProfileMerger`：分离追踪 `baseBuiltInTags` 与 `builtInTags`，防止副配置自定义内置出站污染主配置选择组成员检查（`addPrefix = true`）；保留副配置经 `http_client.detour` / `realm.http_client.detour` 引用的自定义内置出站，并补全 `outbounds[].realm.http_client.detour` 重映射（含空组回退）；
  - `DeclarativePatcher`：`combineArray()` 接收 `targetKey` 并新增 `extractTagKeys()`，支持 1.15 数组形式多 tag（`"tag": [...]`）在 `+key`/`key+`/`key-start`/`key-end` 拼接时按完整 tag 键去重。
- **覆写导入防崩溃、协程取消语义、URL 校验与 UI 状态一致性修复**（`OverrideImportHelper.kt`、`ConfigCompiler.kt`、`HTTPClient.kt`、`ProfileManager.kt`、`EditOverrideScreen.kt`、`ServiceSettingsScreen.kt`、`ProfileOverrideScreen.kt`、`EditProfileViewModel.kt`）：
  - `OverrideImportHelper.detectOverrideType()` 仅对以 `{`/`//`/`/*` 开头的内容调用 `YamlJsonCodec.stripJsonCommentsAndTrailingCommas()` 并以 `runCatching` 保护，根治导入/粘贴含 `/*` 通配符或正则（如 `'https://example.com/*'`、`/https?:\/\/*/`）的 JS/YAML 覆写时主线程直接崩溃；
  - `ConfigCompiler.compile()` 与 `ProfileManager.delete()` 将吞掉 `CancellationException` 的 `runCatching` 改为显式重抛 `CancellationException`；
  - `HTTPClient` 将 `validateInitialUrl(url)` 前移至 `if (!useProxy)` 之前，使直连与代理两条路径统一强制校验 `http`/`https` 协议；
  - `EditOverrideScreen` 在 IO 挂起前把 `pendingDraft` 存入 `EditOverrideEditorViewModel`，避免加载中旋转屏幕丢失导入草稿；
  - `ServiceSettingsScreen` 订阅 `RootDaemonController.isSyncingBootScript` 并在 `isSwitchingMode` / `isSyncingBootScript` 结束后重新同步 `runMode` 与 `rootBootScript`；
  - `ProfileOverrideScreen` 将设置持久化与带 12s 超时的 `checkRootAvailable()` 迁移至 `ServiceTransitions.scope` 并重抛 `CancellationException`，避免切换页面取消写盘；
  - `EditProfileViewModel.updateRemoteProfile()` 改为使用当前 UI 实时状态（`state.remoteUrl`、`state.customUserAgent.trim()`、`state.updateViaProxy`）。
- **单测扩展至 15 类 125 例**：扩充 `RootDaemonControllerScriptTest.kt`、`OverrideImportHelperTest.kt`、`ConfigCompilerTest.kt`、`DeclarativePatcherTest.kt`、`ProfileMergerTest.kt`、`RuntimeTunInjectorTest.kt`、`HTTPClientTest.kt`。

**本地验证与重编结果**
- Go：`gofmt` clean、`go vet` 通过、`go test -race -count=1 ./experimental/naraboxroot/ ./cmd/sing-box/ ./route/...`（`naraboxroot` 57 例全通过）、`go test -count=1 -ldflags "-checklinkname=0" ./experimental/libbox/` 通过；无 tag / 默认全 tags / `GOOS=android GOARCH=arm64` 交叉编译通过。
- 原生核心：`./clients/android/scripts/build_core.sh` 重编通过（NDK `30.0.16248370`，`libbox.aar` 25M / `26,115,112` bytes、`libbox-legacy.aar` 21M / `21,409,082` bytes、`libboxcore.so` 5.8K / `5,872` bytes，`nm -D` 校验 `narabox_run_root` 导出通过）。
- Android：`./gradlew :app:spotlessApply :app:spotlessCheck :app:compileOtherDebugKotlin :app:testOtherDebugUnitTest` 通过（15 类 125 例 0 失败）；`./gradlew :app:assembleOtherDebug`（`144,497,528` bytes，138M）与 `./gradlew :app:assembleOtherRelease`（`NaraBox-1.15.0-beta.6-arm64-v8a.apk` / `universal.apk` `35,461,044` bytes，34M，R8 混淆与签名）全部成功。

## 2026-12-26 — 第十轮深度审计实证 bug 全量修复、单测扩充与全量重编

**Go 核心（`experimental/naraboxroot/`）**
- **启动前先按持久化文件清理残留内核路由规则**（`dns_hijack.go`）：新增 `cleanupPersistedRulesFile()`，首次 `cleanup()` 删除 `root-tun-dns.rules` 之前以 `O_NOFOLLOW` + 普通文件校验读取残留条目（支持 `inet`/`inet6`/`inet_goto`/`inet6_goto`），通过 `netlinkRuleDel` 清除上次异常崩溃遗留的自定义 `priority`/`table` 路由规则并同步清理 `.tmp`，消除直接 unlink 导致的内核规则永久残留。
- **修复自定义外部 `dns_address` 路由环路与低 `iproute2_rule_index` 优先级倒挂**（`dns_config.go`、`dns_hijack.go`）：
  - `rootDnsConfig` 新增 `tunPrefix4`/`tunPrefix6` 记录 TUN 网段前缀；
  - 将 `r.rulePrio` 由硬编码 `100` 改为 `max(cfg.ruleIndex-1, 1)`，避免 `iproute2_rule_index <= 100` 时 DNS 策略规则落到 `sing-tun` 路由规则之后失效；
  - 当 `dns4`/`dns6` 位于 TUN 网段之外（外部 DNS 服务器）时，新增 `addExternalDnsMarkGuard()` 在 `rulePrio - 1` 安装 `fwmark <mark>/<mark> to <dns> goto <ruleIndex>` 豁免规则（并持久化为 `inet_goto`/`inet6_goto`），防止 sing-box 发往外部 DNS 的已标记出站流量被 `to <dns>/32 lookup <table>` 拖回 TUN 形成路由环路。
- **修复 `iptables-restore` 失败回退叠加重复跳转与关闭竞态发布 `command.sock`**（`dns_hijack.go`、`run.go`）：
  - `applyChainSteps()` 在 `iptables-restore` 因 `ctx.Err() != nil` 或 xtables 锁争用（`isIptablesLockError`）失败时立即中止，且回退逐条执行前先校验 `deleteChainFully()` 返回 `true`，防止在脏链/锁争用状态下重复插入 `-I OUTPUT 1` 跳转；
  - `run.go` 在 `os.Rename(stagingSockPath, sockPath)` 前检查 `ctx.Err() != nil`，若退出信号恰好在发布窗口到达则先停 gRPC 并中断启动，避免临终进程对外发布 `command.sock`。
- **单测扩展至 56 例**（`hardening_test.go`）：修正 `TestApplyChainStepsUsesIptablesRestoreAtomicallyAndFallsBack` 假脚本 `-D` 退出码，新增 `TestCleanupRemovesPersistedRulesFileEntriesBeforeUnlink`、`TestExternalDnsAddressInstallsFwmarkGuardAndRespectsLowRuleIndex`、`TestApplyChainStepsAbortsOnRestoreLockOrFailedCleanup`。

**Android 客户端（`clients/android`）**
- **Root 残留清理脚本去除 `awk` 依赖并传播真实退出码**（`RootDaemonController.kt`）：
  - 重写 `buildResidualCleanupScript()`，用纯 POSIX `sh` 辅助函数（`extract_singtun_del_rules`、`extract_singtun_chains`）替代 `awk`（覆盖裁剪 ROM/精简 toybox 环境）；
  - 全链路跟踪 `clean_rc=0`（覆盖 `clean_chain`、含删后校验与 exit 4 锁识别的 `clean_singtun_iptables`、`tableLoops`、`pref 1` 清理），`cleanup_rules_file` 同步支持 `inet_goto`/`inet6_goto` 规则删除，脚本尾在 `ndc ... || true` 后显式 `exit "$clean_rc"`，避免残留清理失败被误判成功而提前删除 `root-tun.shared-dirty`。
- **阻塞 JNI gRPC 调用支持协程取消/超时中断与开机脚本互斥**（`RootDaemonController.kt`、`ServiceTransitions.kt`、`ServiceSettingsScreen.kt`）：
  - `RootDaemonController` 新增 `callCancellableReload()`（`suspendCancellableCoroutine` + `rpcExecutor` + `invokeOnCancellation { client.disconnect() }`）使 `withTimeout(45_000L)` 真正中断挂死的 `serviceReload()` JNI 调用，并新增 `bootScriptMutex` 串行化 `syncBootScript()`；`ServiceSettingsScreen` 为开机脚本开关增加 `isSyncingBootScript` 防重入保护；
  - `ServiceTransitions` 新增 `probeCommandServerAlive()`，在 `withTimeoutOrNull(1_000L)` 取消时调用 `client.disconnect()` 解除挂起的 `getStartedAt()` JNI 阻塞。
- **sing-box 1.15 Schema 覆盖、TUN 注入合并与安全旁路加固**（`RuntimeTunInjector.kt`、`ProfileMerger.kt`）：
  - `RuntimeTunInjector` 补齐 `DIALER_OUTBOUND_TYPES`（新增 `shadowsocksr`/`openvpn`/`openconnect`/`ikev2`/`sstp`/`masque`/`tailcat`）；IPv6 关闭时过滤 `loopback_address` 中的 IPv6 条目；`sharedInterfaces` 与 `bypassRuleSetTags` 改为与现有 `include_interface` / `route_exclude_address_set` 合并去重而非整字段覆写；`applyRootBypassDirect()` 通过 `NON_BYPASSABLE_DIRECT_KEYS` 仅转换纯 `direct` 出站，避免带 `detour`/`bind_interface`/`tls_fragment` 等属性的自定义 `direct` 被误改为内核 `action: "bypass"`；抽出 `stripInboundTlsRoutingMarks()` 同时覆盖 `inbounds[].tls` 与 `services[].tls` 的 `acme(.http_client)`、内联 1.15 `certificate_provider(.http_client)` 与 `reality.handshake`；
  - `ProfileMerger` 抽出 `remapInboundTlsDetours()` 同样覆盖 `inbounds[].tls` 与 `services[].tls` 的 `acme`/`certificate_provider`/`reality.handshake`；副配置节点内联 `http_client.detour` 改在分配置循环内按 `profileTagMap` 重映射（悬空则剥离），修复此前错误使用 `baseTagRenameMap` 的 bug；空分组回退优先避开 `block` 出站并在映射回自身 `selfTag` 时剥离 `detour` 防自环。
- **覆写补丁、JSONC 词法、JS 引擎与网络/文件/数据库持久化加固**（`DeclarativePatcher.kt`、`YamlJsonCodec.kt`、`JsOverrideEngine.kt`、`HTTPClient.kt`、`Files.kt`、`OverrideManager.kt`、`ProfileManager.kt`、`EditOverrideScreen.kt`、`PerAppProxyScreen.kt`、`ProfilesCard.kt`）：
  - `DeclarativePatcher` 新增 `normalizeValue()` 清洗 `key!`/`key-force` 及非 tag 数组内的嵌套修饰符与 `_delete`/`_replace`，并扩展 `shouldMergeByTag()` / `mergeTagKeyedArray()` 支持混合数组及 sing-box 1.15 多 tag 数组（`"tag": [...]`）的 `rule_set` 按 tag 合并；
  - `YamlJsonCodec.stripJsonComments()` 移除 `/* ... */` 时输出空格保留词法边界，遇到未闭合块注释抛出明确 `IllegalArgumentException`；
  - `JsOverrideEngine` 在 `Object.keys(__nb_userOpts).length > 0` 时才执行 `Object.assign`，避免空用户选项撞上脚本冻结的 `NARABOX_OPTIONS`/`ruleOptionsEnable` 抛 `TypeError`；
  - `HTTPClient` 为 `useProxy = true` 路径补齐 `validateInitialUrl()`，为 `useProxy = false` 路径补齐 `maxBytes` UTF-8 字节上限校验；`File.writeTextAtomically()` 改用 `FileOutputStream` + `flush()` + `fd.sync()` 再 `renameTo`；
  - `OverrideManager` 将 `create()`/`update(item, content)`/`update(items)` 全部纳入 `mutationMutex` 并在写文件前复核记录仍存在，新增 `deleteByScopeProfileIds()` 由 `ProfileManager.delete()` 级联清理已删除配置的局部覆写与磁盘文件；
  - `EditOverrideScreen.saveOverride()` 保存前重载最新数据库行再拷贝编辑字段，并为 `runDebugTest()` 增加 `isTesting` 防重入锁；`PerAppProxyScreen.buildPackageList()` 保留同 UID 全部包名且 `onExport` 合并 `missingSelectedSpecs`；`ProfilesCard` 合并配置文件名对齐 `"$nextId.json"`。
- **单测扩展至 15 类 118 例**：扩充 `RootDaemonControllerScriptTest.kt`（含真实 `/bin/sh` 沙箱执行校验 `clean_rc` 0/1 退出码）、`RuntimeTunInjectorTest.kt`、`ProfileMergerTest.kt`、`DeclarativePatcherTest.kt`、`YamlJsonCodecTest.kt`、`JsOverrideEngineTest.kt`、`HTTPClientTest.kt`。

**本地验证与重编结果**
- Go：`gofmt` clean、`go vet` 通过、`go test -race -count=1 ./experimental/naraboxroot/ ./cmd/sing-box/ ./route/...`（`naraboxroot` 56 例全通过）、`go test -count=1 -ldflags "-checklinkname=0" ./experimental/libbox/` 通过；无 tag / 默认全 tags / `GOOS=android GOARCH=arm64` 交叉编译通过。
- 原生核心：`./clients/android/scripts/build_core.sh` 重编通过（NDK `30.0.16248370`，`libbox.aar` 25M / `26,122,031` bytes、`libbox-legacy.aar` 21M / `21,373,049` bytes、`libboxcore.so` 5.8K / `5,872` bytes，`nm -D` 校验 `narabox_run_root` 导出通过）。
- Android：`./gradlew :app:spotlessApply :app:spotlessCheck :app:compileOtherDebugKotlin :app:testOtherDebugUnitTest` 通过（15 类 118 例 0 失败）；`./gradlew :app:assembleOtherDebug`（`144,499,620` bytes，138M）与 `./gradlew :app:assembleOtherRelease`（`NaraBox-1.15.0-beta.6-arm64-v8a.apk` / `universal.apk` `35,452,036` bytes，34M，R8 混淆与签名）全部成功。

## 2026-12-26 — 第九轮全量深度审计实证 bug 修复、单测扩充与全量重编

**Go 核心（`experimental/naraboxroot/`）**
- **双栈 `auto_redirect` 关闭 DNS 劫持时补齐 Android DNS 缓存刷新**（`dns_hijack.go`、`service.go`）：新增 `autoRedirectHijackActive` 跟踪上游 `sing-tun` 原生接管的 DNS 劫持状态并纳入 `hasActiveDnsHijack()`，修复默认双栈 `auto_redirect` 模式下重载为 `dns_mode: "disabled"` 时 `hadHijack` 为 `false` 漏调 `ndc resolver flushdefaultif` 的问题（且不增加任何冗余 iptables 清理 fork）。
- **按链追踪清理失败脏态防止重复 `OUTPUT` 跳转**（`dns_hijack.go`）：新增 `v4Dirty`/`v6NatDirty`/`v6BlockDirty` 按链记录 `deleteChainFullyContext` 失败（如 xtables 锁争用/超时），阻止 `setup()` 在上一轮清理未完成时继续对同一条链执行 `iptables-restore --noflush` 叠加重复 `OUTPUT` 跳转，同时避免异常 `ip6tables` 影响 IPv4 劫持；同步修正 `narabox_root_test.go` 假 `ip6tables` `-D` 退出码及 `hardening_test.go` 子进程 fork 与 `flock` 并行竞态。
- **单测扩展至 53 例**（`hardening_test.go`）：新增 `TestAutoRedirectDualStackDisableHijackFlushesDnsCache` 与 `TestDnsHijackSetupAbortsWhenCleanupFailed`。

**Android 客户端（`clients/android`）**
- **模式切换与启停竞态修复**（`ServiceTransitions.kt`、`ServiceSettingsScreen.kt`、`RootTunService.kt`、`BoxService.kt`、`MainActivity.kt`）：
  - `ServiceTransitions` 新增全局 `isSwitchingMode: StateFlow<Boolean>`（`tryBeginModeSwitch`/`endModeSwitch`）消除离开再进入设置页导致的并发模式切换；`ServiceSettingsScreen.switchRunMode()` 切回 `VPN` 需申请系统授权时改由 Activity 级 `GlobalEventBus.tryEmit(UiEvent.RequestStartService)` 触发 `MainActivity.prepareLauncher`，避免离开设置页后页面级 `ActivityResultLauncher` 已注销导致授权弹窗静默丢失；
  - `RootTunService` / `BoxService` 新增 `awaitStoppingFinished()`，`BoxService.start()` 与 `MainActivity.startService0()` 在发起 `startForegroundService()` 前等待 `Status.Stopping` 结束，修复快速“停→启”请求在 `Stopping` 窗口期被 `onStartCommand()` 静默丢弃的问题。
- **模式隔离与本地代理探测作用域收敛**（`ProfileOverrideScreen.kt`、`ServiceSettingsScreen.kt`、`HTTPClient.kt`）：
  - `ROOT_TUN` 模式下隐藏 `ProfileOverrideScreen` 中仅作用于 VPN 模式的 `Settings.autoRedirect` 卡片以及 `ServiceSettingsScreen` 中仅作用于 VPN 模式的 `allow_bypass` 卡片；
  - `HTTPClient.resolveLocalProxyEndpoint()` 抽出 `selectProxyCandidateFiles()`，仅在 `Settings.serviceMode == ServiceMode.ROOT_TUN` 时读取 `runtime-root.json`，防止崩溃残留文件干扰 `VPN`/`NORMAL` 模式的代理端口探测。
- **sing-box 1.15.0-beta.6 Schema 覆盖补全与解析器加固**（`RuntimeTunInjector.kt`、`ProfileMerger.kt`、`YamlJsonCodec.kt`）：
  - `RuntimeTunInjector` 解析 `route.rule_set[].tag` 改为 `flatMap { asStringList(...) }`，兼容 1.15 数组形式多 tag `rule_set` 匹配 `tunBypassRuleSetTags`；
  - `RuntimeTunInjector.stripRoutingMarks()` 与 `ProfileMerger.remapBaseReferences()` 补全 1.15 新增的 `certificate_providers[].http_client`、`services[].dashboard.http_client` 及 `services[].tls.acme(.http_client)` 路径；
  - `YamlJsonCodec.parseConfigToJsonObject()` 对纯注释 YAML/JSONC 返回空对象而非抛错；`anyToJsonElement()` 对 `BigInteger`/`BigDecimal` 改用 `JsonUnquotedLiteral` 避免 `toDouble()` 精度丢失。
- **Root 脚本与 UI 状态竞态修复**（`RootDaemonController.kt`、`OverrideManager.kt`、`OverrideListScreen.kt`、`EditOverrideScreen.kt`、`PerAppProxyScreen.kt`）：
  - `RootDaemonController.start()` 在 `logFile.writeText("")` 前先 `logFile.delete()` 避免异常 root 属主日志权限拒绝；`buildResidualCleanupScript()` 通过 `command -v` 解析 `iptables`/`ip6tables`/`restore_bin` 替代 `[ ! -x "$restore_bin" ]`；`buildBootScript()` 在 FBE 目录等待循环后补齐 `[ -d ... ] && [ -r ... ] || exit 0` 并在 `am` 启动命令补传 `--user 0`；
  - `OverrideManager` 新增 `mutationMutex` 串行化 `move(itemId, delta)` 与 `delete()`，`OverrideListScreen` 上移/下移改为基于数据库最新列表原子交换，消除快速连点旧快照互相覆盖；
  - `EditOverrideScreen` 将 `editorRef.setSyntax`/`setText` 移入 `if (!editorState.initialized)` 内防止旋屏重置光标与撤销历史；
  - `PerAppProxyScreen.saveSelectedApplications()` 新增 `clearMissing` 参数，勾选/取消普通应用时保留 `missingSelectedSpecs`，仅在显式点击“清除”/“取消全选”/“导入”时清空。
- **单测扩展至 15 类 109 例**：扩充 `HTTPClientTest.kt`、`YamlJsonCodecTest.kt`、`RootDaemonControllerScriptTest.kt`、`RuntimeTunInjectorTest.kt`、`ProfileMergerTest.kt`。

**本地验证与重编结果**
- Go：`gofmt` clean、`go vet` 通过、`go test -race -count=1 ./experimental/naraboxroot/ ./cmd/sing-box/ ./route/...`（`naraboxroot` 53 例全通过）、`go test -count=1 -ldflags "-checklinkname=0" ./experimental/libbox/` 通过；无 tag / 默认全 tags / `GOOS=android GOARCH=arm64` 交叉编译通过。
- 原生核心：`./clients/android/scripts/build_core.sh` 重编通过（NDK `30.0.16248370`，`libbox.aar` 25M / `26,091,368` bytes、`libbox-legacy.aar` 21M / `21,487,237` bytes、`libboxcore.so` 5.8K / `5,872` bytes，`nm -D` 校验 `narabox_run_root` 导出通过）。
- Android：`./gradlew :app:spotlessApply :app:spotlessCheck :app:compileOtherDebugKotlin :app:testOtherDebugUnitTest` 通过（15 类 109 例 0 失败）；`./gradlew :app:assembleOtherDebug`（`144,494,352` bytes，138M）与 `./gradlew :app:assembleOtherRelease`（`NaraBox-1.15.0-beta.6-arm64-v8a.apk` / `universal.apk` `35,450,328` bytes，34M，R8 混淆与签名）全部成功。

## 2026-12-25 — 第八轮 TUN 资源与性能优化 + 同类实证 bug 深度修复与全量重编

**Go 核心（`experimental/naraboxroot/`）**
- **TUN 内核包路径热点优化：端口 53 作用域 `OUTPUT` 跳转 + loopback 早退 + 合并 owner UID 区间**（`dns_hijack.go`、`dns_config.go`）：
  - 将 `narabox-dns-out`（IPv4/IPv6 `nat OUTPUT`）与 `narabox-dns-v6blk`（IPv6 `filter OUTPUT`）的钩子跳转由无条件 `-I OUTPUT 1 -j <chain>` 收窄为 `-I OUTPUT 1 -p udp --dport 53 -j <chain>` 与 `-I OUTPUT 1 -p tcp --dport 53 -j <chain>`，使全部非 DNS 连接（及 `filter OUTPUT` 中每一个 IPv6 数据包）彻底绕开子链与逐条 `-m owner` 内核凭证检查；链首追加 `-o lo -j RETURN` 加速本机 DNS 短路返回；
  - `appendOwnerExcludeSteps()` 使用 `ranges.Merge` 将 `0`、`appUID` 与 `excludedRanges` 合并为最少连续 `--uid-owner start-end` 区间，消除重复与相邻单 UID 规则；
  - `deleteChainFullyContext()` 同步清理 `udp/53`、`tcp/53` 与历史无条件跳转，兼容升级/崩溃残留。
- **TUN 突发流量后待机内存自动回收**（`sys.go`、`run.go`）：在现有 App UID 看门狗节拍内（零新增 goroutine/定时器）挂接 `idleHeapTrimmer`，基于无 STW 的 `runtime/metrics`（`/memory/classes/heap/free:bytes`）监测可归还堆页；当活跃连接数（优先读 `adapter.ConnectionManager.Count()`，回退 `TrafficManager.ConnectionsLen()`）归零或较峰值骤降、可归还空闲堆 `>= 16 MiB` 且距上次回收已超过 `60s` 冷却期时调用 `FreeOSMemory()` 及时归还内核页，补足大内存 Android 机型上上游 `oomkiller` 可用内存策略（仅在全机 `MemAvailable <= 128–512 MiB` 时触发）长期不释放峰值 RSS 的短板。
- **单测扩展至 51 例**（`hardening_test.go`）：更新 `TestDeleteChainFullyStopsAfterJumpRemoval`，新增 `TestDnsHijackScopesOutputJumpsToPort53AndMergesOwnerUIDRanges` 与 `TestIdleHeapTrimmerReclaimsAfterBurstAndHonorsCooldown`。

**Android 客户端（`clients/android`）**
- **TUN 编译、IPC、快速直通与 Root Shell 资源/性能优化**：
  - `YamlJsonCodec.kt`、`ConfigCompiler.kt`、`RootTunService.kt`、`BoxService.kt`：新增 `YamlJsonCodec.compactJson()` 与 `ConfigCompiler.compile(..., prettyPrint = ...)`，运行时编译（`RootTunService` / `BoxService`）关闭缩进美化输出紧凑 JSON，显著降低大订阅配置下的 JVM 堆、JNI UTF-8 拷贝、`runtime-root.json` 写盘与 Go 解析开销（`EditOverrideScreen` 调试预览继续保留 `prettyPrint = true`）；
  - `BoxService.kt`：`hasLegacyGvisorStack()` 预检增加 `!rawContent.contains("stack")` 短路，修复此前仅检查 `"mixed"` 命中绝大多数配置中的 `"type": "mixed"` 入站、导致 VPN 零解析直通快路径仍被迫完整解析整份多 MB JSON DOM 的性能退化；
  - `RootDaemonController.kt`：`readProcStat()`、`buildVerifiedSignalScript()`、`buildStopAndWaitScript()` 改用 POSIX `sh` 内建 `IFS= read -r stat_line < /proc/$pid/stat` 替代 `cat` 子进程 fork（停服轮询最多省去 ~120 次 `cat` fork）；`resolveTargetDaemon()` 复用单次 `readProcStat()` 结果；`buildResidualCleanupScript()` 的 `clean_chain()` 同步清理 `udp/53`、`tcp/53` 与历史无条件跳转；
  - `EditOverrideScreen.kt`：改为在 `DisposableEffect.onDispose` 拍取 `editorState.codeText`，消除编辑大脚本时每次击键在主线程拷贝最高 2 MB 正文造成的卡顿，并守卫异步保存后已离开页面时的 `navController.navigateUp()` 误退栈。
- **同类实证 bug 深度排查与修复**：
  - `RootDaemonController.kt`：`reload()` 失败/取消回滚磁盘旧配置的 `operationMutex.withLock` 外层补上 `withContext(NonCancellable)`，修复调用方取消协程时跳过锁与旧配置恢复的 bug；`syncBootScript(true)` 改用 `.tmp` + `chmod 755` + `mv -f` 原子写入开机脚本；
  - `RootTunService.kt`：`startInternal()` 启动成功后立即捕获 `startedGen` 并在两个取消/未切入 `Started` 回滚分支均传入 `expectedGeneration = startedGen`，防止滞后取消误杀新会话守护进程；
  - `BoxService.kt`：`stopAndAlert()` 为 `unregisterReceiver` 加 `runCatching` 防 `IllegalArgumentException` 跳过 `Status.Stopped` 卡死 `awaitStopped()`，并在已进入 `Status.Stopping` 时不提前抢设 `Status.Stopped`/`stopSelf()`；
  - `ServiceNotification.kt`：将 `receiverRegistered`、屏幕广播注册与 `commandClient.connect()`/`disconnect()` 与 `closed` 统一纳入 `notificationBuilderLock`，彻底封堵 `start()` 在 `close()` 之后仍连上 1 Hz 后台 `Status` gRPC 流泄漏功耗/IPC 以及跨线程 `unregisterReceiver` 竞态；
  - `RuntimeTunInjector.kt`：`stripRoutingMarks()` 补全 `cloudflared` 入站 `control_dialer`/`tunnel_dialer`、以及内联对象形式 `http_client`（`route.rule_set[].http_client`、`inbounds[].http_client`/`realm.http_client`/`tls.acme.http_client`、`outbounds[].http_client`、`services[].verify_client_url[]`）中的 `routing_mark` 剥离，彻底对齐 sing-box 1.15 `auto_redirect` 校验；
  - `ProfileMerger.kt`：兼容 sing-box 1.15 对象形式 `selector.default`（`OutboundReference`）的重映射与空分组清理；`remapBaseReferences()` 补全 `route.geoip`/`geosite.download_detour`、`route.rule_set[].http_client.detour`、`experimental.clash_api.external_ui_download_detour`、`services[].mesh_with[].detour`/`verify_client_url[].detour`、`outbounds[].http_client.detour` 以及 `inbounds[]`（`cloudflared`、`tailcat`、`hysteria2`、`tls.acme`/`reality`、`shadowtls`）的全部出站引用位点（且不误改非 `tailcat` `ListenOptions.detour` 入站引用）；
  - `DashboardViewModel.kt`、`ServiceSettingsScreen.kt`、`ScriptOptionsSheet.kt`、`OverrideListScreen.kt`：`reloadStartedAt()` 记录并取消旧重试协程且显式重抛 `CancellationException`（防快速启停后旧失败循环覆盖 `serviceStartTime = null`）；`ServiceSettingsScreen.switchRunMode()` 与 `ScriptOptionsSheet` 显式重抛 `CancellationException`；`ScriptOptionsSheet` 与 `OverrideListScreen` 写库前先 `OverrideManager.get(id)` 读取最新记录再更新，杜绝并发开关/刷新覆盖或复活已删除覆写项。
- **单测扩展至 15 类 101 例**：扩充 `RootDaemonControllerScriptTest.kt`、`BoxServiceTest.kt`、`ConfigCompilerTest.kt`、`RuntimeTunInjectorTest.kt`、`ProfileMergerTest.kt`。

**本地验证与重编结果**
- Go：`gofmt` clean、`go vet` 通过、`go test -race -count=1 ./experimental/naraboxroot/ ./cmd/sing-box/ ./route/...`（`naraboxroot` 51 例全通过）、`go test -count=1 -ldflags "-checklinkname=0" ./experimental/libbox/` 通过；无 tag / 默认全 tags / `GOOS=android GOARCH=arm64` 交叉编译通过。
- 原生核心：`./clients/android/scripts/build_core.sh` 重编通过（NDK `30.0.16248370`，`libbox.aar` 25M / `26,105,893` bytes、`libbox-legacy.aar` 21M / `21,418,893` bytes、`libboxcore.so` 5.8K / `5,872` bytes，`nm -D` 校验 `narabox_run_root` 导出通过）。
- Android：`./gradlew :app:spotlessApply :app:spotlessCheck :app:compileOtherDebugKotlin :app:testOtherDebugUnitTest` 通过（15 类 101 例 0 失败）；`./gradlew :app:assembleOtherDebug`（`144,493,904` bytes，138M）与 `./gradlew :app:assembleOtherRelease`（`NaraBox-1.15.0-beta.6-arm64-v8a.apk` / `universal.apk` `35,444,180` bytes，34M，R8 混淆与签名）全部成功。

## 2026-12-25 — 第七轮深度审计实证 bug 全量修复、单测扩充与全量重编

**Go 核心（`experimental/naraboxroot/`）**
- **修复部分链安装失败与 xtables 锁争用导致 `cleaned`/`initialCleanDone` 误置为 `true`**（`dns_hijack.go`）：新增 `v4Touched`/`v6NatTouched`/`v6BlockTouched` 在尝试安装链之前即记录触碰状态，使 `cleanup()` 在 `initialCleanDone == true` 且安装中途失败（`*Active` 仍为 `false`）时仍必定清扫该链；`deleteChainFully()` / `deleteChainFullyContext()` 返回清理是否真正成功并识别 xtables 锁错误（`exit status 4` / `xtables lock`）及超轮次上限，避免锁争用或超时后误标干净导致下一次 `iptables-restore --noflush` 叠加重复 `OUTPUT` 跳转。
- **单测扩展至 49 例**（`hardening_test.go`）：新增 `TestCleanupSweepsTouchedChainAfterPartialSetupFailureAndLockError`。

**Android 客户端（`clients/android`）**
- **修复 `probeRunning()` 崩溃探活抹掉残留标记导致 `sing-box-*` 内核规则永久残留**（`RootDaemonController.kt`）：
  - `probeRunning()` 改用 `resolveTargetDaemon()` 兜底 `pidFile` 恢复存活守护进程（避免 `root-tun.state` 缺失时误拆活进程 DNS 链与控制 socket），并同步删除 `command.sock.tmp`；
  - 探活发现崩溃残留且仅做 `includeSharedSingTun = false` 清理时，持久化 `root-tun.shared-dirty` 标记（含自定义 `iproute2_table_index`）纳入 `hasLeftoverState()`，确保后续 `ServiceTransitions` 切模式或重启时仍执行 `includeSharedSingTun = true` 完整清理（仅在清理成功后删除该标记；`stopInternal()` 清理失败时同样保留标记）；
  - `stopInternal()` 仅将 `"EXITED_CLEAN"` 视作优雅退出（`"NOT_RUNNING"` 走完整残留清理与 `chown -h -R`）；
  - `buildStopAndWaitScript()` 修复旧版 toybox 不支持 `sleep 0.1` 回退 `sleep 1` 时步进仍为 1 导致阻塞最长 120 秒的问题（回退 `sleep 1` 时步进改为 `+10`）；
  - `start()` 修复 `repeat(5)` 内误用 `return@repeat`（等同 `continue`）导致重复 `su` 与 5 次写状态文件；`syncBootScript(false)` 校验 `rm -f` 退出码并在 `ServiceSettingsScreen` 切模式失败时提示且不误清 `rootBootScriptEnabled`。
- **修复 `RootTunService` 停服/告警竞态与 `ServiceNotification` 残余通知竞态**（`RootTunService.kt`、`ServiceNotification.kt`）：
  - `RootTunService` 引入 `serviceSessionSeq` 会话序号，`stopService()` 持锁复核会话与 `Status.Stopping` 并携带 `expectedGeneration`，`stopAndAlert()` 在 `Status.Stopping` 时不再提前切 `Status.Stopped`/`stopSelf()` 破坏 `awaitStopped()` 屏障，消除旧停服协程误杀新启动守护进程的竞态；
  - `ServiceNotification` 新增锁内 `closed` 标记并将 `notify()` 纳入 `notificationBuilderLock`、`close()` 同步 `cancel(notificationId)`，杜绝退服后异步状态回调重新弹出不可划掉的常驻通知。
- **修复 `RuntimeTunInjector` 协议冲突、`NORMAL` 调优错配与 1.15 `routing_mark` 遗漏**（`RuntimeTunInjector.kt`）：
  - `applyDialerOptions()` 对 `anytls`（上游 `protocol/anytls/outbound.go` 禁止 `tcp_fast_open`）及已含 `network_strategy`/`network_type` 的出站跳过注入 `tcp_fast_open`，避免开启 TFO 后配置校验崩溃；
  - 将 `networkStrategy`/`fallbackDelay` 移至 `runMode != ServiceMode.ROOT_TUN` 公共路由段使 `NORMAL` 模式同样生效，并让 `hasNonDefaultTuning()` 在 `NORMAL` 模式下忽略纯 TUN 选项；`ROOT_TUN` 下对 `"default_mark": null`/空值同样补写 `0x04000000`；`stripRoutingMarks()` 补齐 `services[].mesh_with[].routing_mark`（`DERPMeshOptions`）与 `tailcat` inbound 顶层 `routing_mark`。
- **修复 `ProfileMerger` 悬空/循环 detour、JS `async main` 静默置空与 `Files` 原子写权限窗口**（`ProfileMerger.kt`、`JsOverrideEngine.kt`、`Files.kt`）：
  - `ProfileMerger` 剔除副配置节点指向未合并副 `endpoints`/未知 tag 以及副配置同名分组（防与主分组形成循环）的 `detour`；丢弃空分组时将回退 tag 同步重映射至 `route.rules`/`dns.servers`/`rule_set`/`ntp`/`endpoints`/`services`/`http_clients` 及出站 `detour`；
  - `JsOverrideEngine` 检测并拒绝返回 `Promise` 的 `async main()`（防止 `JSON.stringify` 将配置静默清空为 `{}`）；
  - `File.writeTextAtomically(..., ownerOnly = true)` 改为先建空临时文件并设 `0600` 再写入正文，消除短暂权限窗口。
- **修复 `EditOverrideScreen` 大脚本旋屏崩溃、多用户扫描覆盖、协程取消吞没与 `narabox://` 扫码校验**（`EditOverrideScreen.kt`、`OverrideListScreen.kt`、`PerAppProxyScreen.kt`、`QRScanViewModel.kt`）：
  - `EditOverrideScreen` 将最高 2 MB 的代码正文由 `rememberSaveable`（Binder `Bundle`）迁至 `EditOverrideEditorViewModel`，消除大脚本切后台/旋屏触发 `TransactionTooLargeException` 崩溃；
  - `OverrideListScreen`（文件/URL 导入）与 `EditOverrideScreen`（调试运行）将 `runCatching` 替换为显式重抛 `CancellationException`；
  - `PerAppProxyScreen` 扫描中国应用改以 `packageCache.spec` 建键防止双开/工作空间应用互相覆盖、为合成副用户包保护 `publicSourceDir == null`、并在非 Root/查询失败时的剪贴板导入中同步保留导入的 `#userId` 条目；
  - `QRScanViewModel` 放行 `narabox://import-remote-profile` 与 `MainActivity`/`AndroidManifest` 对齐。
- **单测扩展至 15 类 98 例**：扩充 `RootDaemonControllerScriptTest.kt`、`RuntimeTunInjectorTest.kt`、`ProfileMergerTest.kt`、`JsOverrideEngineTest.kt`、`PerAppProxyClipboardTest.kt`。

**本地验证与重编结果**
- Go：`gofmt` clean、`go vet` 通过、`go test -race -count=1 ./experimental/naraboxroot/ ./cmd/sing-box/ ./route/...`（`naraboxroot` 49 例全通过）、`go test -count=1 -ldflags "-checklinkname=0" ./experimental/libbox/` 通过；无 tag / 默认全 tags / `GOOS=android GOARCH=arm64` 交叉编译通过。
- 原生核心：`./clients/android/scripts/build_core.sh` 重编通过（NDK `30.0.16248370`，`libbox.aar` 25M / `26,132,660` bytes、`libbox-legacy.aar` 21M / `21,388,750` bytes、`libboxcore.so` 5.8K / `5,872` bytes，`nm -D` 校验 `narabox_run_root` 导出通过）。
- Android：`./gradlew :app:spotlessApply :app:spotlessCheck :app:compileOtherDebugKotlin :app:testOtherDebugUnitTest` 通过（15 类 98 例 0 失败）；`./gradlew :app:assembleOtherDebug`（`144,492,777` bytes）与 `./gradlew :app:assembleOtherRelease`（`NaraBox-1.15.0-beta.6-arm64-v8a.apk` / `universal.apk` `35,440,996` bytes，34M，R8 混淆与签名）全部成功。

## 2026-12-25 — 第六轮深度审计实证 bug 全量修复、单测扩充与全量重编

**Go 核心（`experimental/naraboxroot/`）**
- **gRPC 重载取消联动守护进程生命周期 & `stopping` 守卫**（`service.go`）：`ServiceReload(ctx)` 通过 `context.AfterFunc(h.ctx, cancel)` 将守护进程退出取消信号联动至 `reloadCtx`，并在 `applyConfigLocked()` 关键阶段补充 `h.stopping.Load()` 检查，避免停服（`SIGTERM`/`ServiceStop`）到来时 gRPC 在途重载继续执行 `setupDnsHijack()` 阻塞 `reloadMu`。
- **Doze 暂停/唤醒移出主事件循环并实现实例级幂等**（`run.go`、`service.go`）：新增独立单 worker `runPauseWorker()` 处理 `pauseNotify`，避免重载持锁期 `DevicePause()` 阻塞主 `select` 响应停服信号；引入 `appliedPaused` 跟踪当前实例暂停状态（每次新实例启动/回滚后重置），消除重载结束补暂停与等待中的 `DevicePause()` 重复触发 `FreeOSMemory()` STW GC。
- **单测扩展至 48 例**（`hardening_test.go`）：新增 `TestServiceReloadCancelsWhenDaemonContextCanceled` 与 `TestPauseWorkerAndAppliedPauseIdempotency`。

**Android 客户端（`clients/android`）**
- **补齐 `BoxService.awaitStopped()` 停服屏障消除模式切换竞态**（`BoxService.kt`、`ServiceTransitions.kt`）：`BoxService` 新增静态 `activeServiceStatus` StateFlow 与 `awaitStopped()`，`ServiceTransitions.stopEverythingLocked()` 与 `awaitLibboxStopped()` 等待 `BoxService.stopService()` 完成 `Settings.startedByUser = false` 落盘、`stopSelf()` 与 `Status.Stopped` 转换后再放行，修复从 VPN/NORMAL 切换到 `ROOT_TUN` 或快速重启时 `startedByUser` 被旧停服尾段覆写回 `false` 或启动请求被 `Stopping` 吞掉的竞态。
- **修复多用户 `#userId` 剪贴板导入/导出**（`PerAppProxyScreen.kt`）：抽出纯函数 `parseClipboardPackageSpecs()`、`matchImportedPackageSpec()`、`buildExportPackageSpecs()`；导出保留 `packageCache.spec`（含 `#userId`）并合并 `preservedSecondarySpecs`，导入按与加载一致的 `spec` / `userId == 0 && packageName` 语义匹配。
- **修复覆写补丁、配置合并、JSONC 识别与 TUN 冲突清理边界**（`DeclarativePatcher.kt`、`RuntimeTunInjector.kt`、`ProfileMerger.kt`、`OverrideImportHelper.kt`）：
  - `DeclarativePatcher` 在新建嵌套对象、新增或 `_replace` 带 `tag` 数组项及 `+key`/`key+` 项时同样执行 `applyPatch`，使键修饰符（`+`、`-`、`!` 等）不再原样泄漏进输出 JSON；
  - `RuntimeTunInjector.stripRoutingMarks()` 补齐 `inbounds[].tls.reality.handshake` 与 ShadowTLS `handshake`/`handshake_for_server_name` 的 `routing_mark` 剥离；VPN 模式仅在 `tunIndex >= 0 || ensureTunInbound` 时注入 `narabox-mixed-in`；
  - `ProfileMerger` 为主配置内置出站重映射 `detour`，并保留副配置节点 `detour` 引用的自定义内置出站（防悬空），同时剔除指向未合并副配置分组的悬空 `detour`；
  - `OverrideImportHelper.detectOverrideType()` 支持先剥离 JSONC 前导/尾随注释再识别 `{...}`，避免无扩展名注释 JSONC 被误判为 JS。
- **修复覆写编辑加载竞态、合并配置未重载与页面协程取消**（`EditOverrideScreen.kt`、`ProfilesCard.kt`、`NetworkTuningScreen.kt`、`ServiceSettingsScreen.kt`、`OverrideListScreen.kt`、`PerAppProxyScreen.kt`）：
  - `EditOverrideScreen` 在异步加载完成（`initialized`）前禁用保存/测试按钮并在 `saveOverride()` 入口拦截，避免加载瞬间点击保存新建空白覆写；
  - `ProfilesCard` 合并配置选中后通过 `onProfileSelected(created.id)` 触发运行中服务重载，并显式重抛 `CancellationException`；
  - `NetworkTuningScreen`、`ServiceSettingsScreen`（含 `vpnPermissionLauncher` 与全部开关/弹窗）、`OverrideListScreen`（总开关）与 `PerAppProxyScreen`（模式/应用保存）统一迁至 Application 级 `ServiceTransitions.scope`，避免立即返回取消持久化或重载提示，并清理未用 `rememberCoroutineScope()`。
- **单测扩展至 15 类 91 例**：新增 `PerAppProxyClipboardTest.kt`，扩充 `DeclarativePatcherTest.kt`、`RuntimeTunInjectorTest.kt`、`ProfileMergerTest.kt`、`OverrideImportHelperTest.kt`。

**本地验证与重编结果**
- Go：`gofmt` clean、`go vet` 通过、`go test -race -count=1 ./experimental/naraboxroot/ ./cmd/sing-box/ ./route/...`（`naraboxroot` 48 例全通过）、`go test -count=1 -ldflags "-checklinkname=0" ./experimental/libbox/` 通过；无 tag / 默认全 tags / `GOOS=android GOARCH=arm64` 交叉编译通过。
- 原生核心：`./clients/android/scripts/build_core.sh` 重编通过（NDK `30.0.16248370`，`libbox.aar` 25M、`libbox-legacy.aar` 21M、`libboxcore.so` 5.8K，`nm -D` 校验 `narabox_run_root` 导出通过）。
- Android：`./gradlew :app:spotlessApply :app:spotlessCheck :app:compileOtherDebugKotlin :app:testOtherDebugUnitTest` 通过（15 类 91 例 0 失败）；`./gradlew :app:assembleOtherDebug`（144,492,518 bytes）与 `./gradlew :app:assembleOtherRelease`（`NaraBox-1.15.0-beta.6-arm64-v8a.apk` / `universal.apk` 35,436,432 bytes，34M，R8 混淆与签名）全部成功。

## 2026-12-25 — 规范对齐、卫生清理、单测补齐与零风险包体积优化

**项目规范（`docs/narabox/AI_AGENT_GUIDE.md`）**
- 修正过时路径与 socket 规范描述（`experimental/naraboxroot/`、暂存 `command.sock.tmp` + `umask(0o117)` + `Lchown` + 原子 `Rename`），扩展上游零 diff 承诺至 `option/`/`route/`/`daemon/`/`protocol/`。
- 沉淀第 5/6 轮实证 Bug 防复发硬规则：Go 清理超时状态守卫、Doze 回滚保活、单测 `filemanager.WithDefault` 隔离；Android 协程 `CancellationException` 禁吞、持久化迁至 `ServiceTransitions.scope`、`writeTextAtomically`、Shell 去 `|| true` 与 `starttime` 核验、多语言字符串一致性与上游 `.golangci.yml` v2 / `.editorconfig` 对齐。

**Go 核心（`experimental/naraboxroot/`）**
- 抽离 `runReloadWorker()`（`run.go`），在 `hardening_test.go` 新增 `TestRunReloadWorkerCoalescesBurstSignals`、`TestDevicePauseAndWakeDeduplicateRedundantCalls`，`naraboxroot` 单测扩展至 **46 例**。

**Android 客户端（`clients/android`）**
- **代码卫生与作用域加固**：删除 `RootDaemonController.isTargetAlive` 死代码、`DeclarativePatcher` 未用 `key` 参数、3 处未用 import（`RootTunService`/`ProfileMerger`/`ServiceSettingsScreen`），将 `HTTPClient`/`ServiceSettingsScreen` 内联 FQN 规范为顶层 import；`EditOverrideScreen`（保存）与 `OverrideListScreen`（开关/远程更新/排序/删除）持久化迁移至 Application 级 `ServiceTransitions.scope` 并显式重抛 `CancellationException`。
- **单测命名规范与高价值补齐（扩展至 14 类 84 例）**：统一 `ConfigCompilerTest.kt` 为反引号命名并改用 `runTest`，补齐 JSON+YAML+JS 混合编排、报错日志保留与 `validator` 映射单测；新增 `FilesTest.kt`（原子写入与 `ownerOnly` 权限）、`ServiceNotificationTest.kt`（网速格式化），并在 `RootDaemonControllerScriptTest.kt` 补齐 `parseState` 与 `extractConfiguredRouteTables` 单测。
- **零风险 APK 体积优化**：`gradle.properties` 显式开启 `android.r8.optimizedResourceShrinking=true`，`app/build.gradle.kts` 排除 `META-INF/*.version`、`META-INF/NOTICE*`、`kotlin/**/*.kotlin_builtins`、`kotlin-tooling-metadata.json`（确认无 `kotlin-reflect` 依赖），Release APK 减少 130+ 条冗余元数据条目与 ~35 KB 体积（`35,468,267` → `35,433,692` bytes，34M）。

**本地验证结果**
- Go：`gofmt` clean、`go vet` 通过、`go test -race -count=1 ./experimental/naraboxroot/ ./cmd/sing-box/ ./route/...`（`naraboxroot` 46 例全通过）、`go test -count=1 -ldflags "-checklinkname=0" ./experimental/libbox/` 通过；无 tag / 默认全 tags / `GOOS=android GOARCH=arm64` 交叉编译通过。
- Android：`./gradlew :app:spotlessApply :app:spotlessCheck :app:compileOtherDebugKotlin :app:testOtherDebugUnitTest :app:assembleOtherDebug` 通过（14 类 84 项单测 0 失败）；`./gradlew :app:assembleOtherRelease` 成功（`NaraBox-1.15.0-beta.6-arm64-v8a.apk` 35,433,692 bytes）。

## 2026-12-25 — TUN 资源/功耗深度优化与同类问题专项修复（第二轮）

**Go 核心（`experimental/naraboxroot/`）**
- **Doze 自适应看门狗退避（省电 6 倍）**（`sys.go`、`run.go`）：`runAppUIDWatchdogWithPause()` 在 Android Doze 休眠期将 UID 探活间隔由 `10s` 自动退避至 `60s`（减少 83% 待机定时器唤醒），收到 `SIGUSR2` 唤醒信号时立即重置回 `10s`。
- **Doze 重复信号去重防多余 STW GC & `SIGHUP` 单 worker 合并**（`service.go`、`run.go`）：`DevicePause()`/`DeviceWake()` 用 `desiredPaused.Swap(...)` 去重重复信号，避免重复触发 `runtimeDebug.FreeOSMemory()` 引起的全停 GC 与内核页回收；`SIGHUP` 改为单后台 worker + 容量 1 队列合并（1 在途 + 最多 1 待执行），消除突增信号派生无界协程的问题。
- **跳过未激活 iptables 链的冗余拆链 fork**（`dns_hijack.go`）：`rootDnsHijack` 记录 `initialCleanDone`，首次全量清链（或超时恢复）之后，后续重载/退服仅对实际激活的链（`v4Active`/`v6NatActive`/`v6BlockActive`）调用 `iptables`/`ip6tables`，默认双栈 `auto_redirect` 模式下重载与退服拆链 fork 从 9+ 次降至 0 次。
- **单测扩展至 44 例**（`hardening_test.go`）：新增 `TestCleanupSkipsInactiveChainsAfterInitialClean`、`TestWatchdogBacksOffDuringDozeAndResumesOnWake`。

**Android 客户端（`clients/android`）**
- **单次 `su` 脚本完成停止等待与 PID 核验，削减启停期 Shell 往返**（`RootDaemonController.kt`）：
  - 新增 `buildStopAndWaitScript()` 将 `SIGTERM` → 9 秒内轮询 → `SIGKILL` → 3 秒内轮询收敛为单次 root shell 执行，并在发 `SIGTERM` 与 `SIGKILL` 前均核验 `/proc/<pid>/stat` 非僵尸且 `starttime` 一致（防 PID 复用误杀），将停服期最高 ~120 次 Java↔libsu 往返压至 1 次；
  - `start()` 轮询改为每 100ms 零 `su` 探测 `LocalSocket`，每 400ms 才执行一次 `su` 核验进程存活，大幅减少启动期 root shell 抖动；`setDeviceIdle()` 在停服态直接早退；`syncBootScript()` 正确重抛 `CancellationException`。
- **通知栏状态零冗余 JNI/字符串分配**（`ServiceNotification.kt`）：在 `notificationBuilderLock` 内缓存 `lastUplink`/`lastDownlink`，网速未变时跳过 `formatBytes()` JNI 调用、字符串拼接与通知构建；`close()` 在锁内同步重置缓存。
- **同类生命周期、Doze 与取消吞没修复**（`BoxService.kt`、`ServiceTransitions.kt`、`RootPackageResolver.kt`、`UpdateProfileWork.kt`、`ServiceSettingsScreen.kt`、`ScriptOptionsSheet.kt`、`ProfilesCard.kt`、`EditProfileContentViewModel.kt`）：
  - **修复 `ServiceTransitions.awaitLibboxStoppedInternal()` 误吞探测超时**：`withTimeoutOrNull(1_000L)` 内的 `runCatching` 改为显式重抛 `CancellationException`，修复 gRPC 探活超时被误判为“已停止”的反逻辑 bug；
  - `BoxService` 的 `idleModeUpdates` 改为 `Channel.CONFLATED` 并在启动完成时同步初始 Doze 态、`startService()` 未转换成功时同步关闭 `fileDescriptor` 与 `DefaultNetworkMonitor`、`serviceReload0()` 成功后更新前台通知标题、`unregisterReceiver` 加 `runCatching` 保护、重抛 `CancellationException`；
  - `RootPackageResolver.listAllUserPackagesResult()` 与 `UpdateProfileWork.doWork()` 正确重抛 `CancellationException`；
  - `ServiceSettingsScreen` 开机脚本开关、`ScriptOptionsSheet` 选项保存、`ProfilesCard` 配置合并均迁移至 `ServiceTransitions.scope`，防止退出页面/关闭弹窗中途取消持久化；`EditProfileContentViewModel` 改为 `writeTextAtomically()`。
- **单测扩展至 77 例**（`RootDaemonControllerScriptTest.kt`）：新增 `buildStopAndWaitScript` 单测。

**本地验证结果**
- Go：`gofmt` 为空、`go vet ./cmd/sing-box/ ./experimental/naraboxroot/` 通过、`go test -race -count=1 ./experimental/naraboxroot/ ./cmd/sing-box/ ./route/...`（`naraboxroot` 44 例全通过）、`go test -ldflags "-checklinkname=0" ./experimental/libbox/` 通过；无 tag / 默认全 tags / `GOOS=android GOARCH=arm64` 交叉编译全通过。
- 原生库：`./clients/android/scripts/build_core.sh` 重编通过（`libbox.aar` 25 MB、`libbox-legacy.aar` 21 MB、`libboxcore.so` 5.8 KB，`nm -D` 校验 `narabox_run_root` 导出通过）。
- Android：`./gradlew :app:spotlessApply :app:spotlessCheck :app:compileOtherDebugKotlin :app:testOtherDebugUnitTest :app:assembleOtherDebug` 通过（77 项单测 0 失败）；`./gradlew :app:assembleOtherRelease` 成功（输出 `NaraBox-1.15.0-beta.6-arm64-v8a.apk`、`NaraBox-1.15.0-beta.6-universal.apk`，均 34M，含 R8 混淆与签名）。

## 2026-12-25 — 五次深度审计实证 bug 全量修复、原生库与 Release 重编

**Go 核心（`experimental/naraboxroot/`）**
- **回滚保留 Doze 暂停态 & 关闭 DNS 劫持补刷缓存**（`service.go`）：`rollbackConfigLocked()` 在 `StartOrReloadService` 恢复 `lastGoodConfig` 后，若 `desiredPaused` 为真则补调 `applyPauseLocked(true)`，避免 Doze 期间失败重载唤醒回滚实例；`applyConfigLocked()` 新增 `hasActiveDnsHijack()`，从启用 DNS 劫持切换为关闭劫持时同样调用 `flushAndroidDnsCache()` 清空旧解析缓存。
- **修复 `cleanup()` 超时误标 `cleaned = true` 与保留位 `default_mark` 告警**（`dns_hijack.go`、`dns_config.go`）：`cleanup()` 仅在 `ctx.Err() == nil`（预算内完整拆除链）时才置 `r.cleaned = true`，防止清理超时后下一次 `setup()` 跳过清理并用 `iptables-restore --noflush` 叠加重复 `OUTPUT` 跳转；Android 非 `auto_redirect` 模式下若自定义 `route.default_mark` 与 `netd` 保留掩码 `0xE31FFFFF` 重叠，记录明确的 Warn 告警。
- **单测扩展至 42 例**（`hardening_test.go`）：新增 `TestCleanupTimeoutLeavesCleanedFalse`、`TestParseRootDnsConfigFlagsAndroidReservedDefaultMark`、`TestRollbackPreservesDesiredPausedAndFlushOnDisableHijack`。

**Android 客户端（`clients/android`）**
- **Root 守护进程并发串行化、代际保护与状态文件防损坏**（`RootDaemonController.kt`、`RootTunService.kt`、`ServiceTransitions.kt`、`Application.kt`）：
  - `RootDaemonController` 引入 `operationMutex` 与 `launchGeneration` 代际号，串行化 `start`/`stop`/`probeRunning` 与 `reload` 前后状态读写（释放阻塞 45s gRPC RPC 期间的锁，通过新增无破坏性的 `signalTerminateIfRunning()` 快速中断在途重载），避免 `ServiceTransitions.stopEverythingLocked()`、`RootTunService.stopService()` 与 `onDestroy()` 后台线程并发执行 `stopInternal()` 误删新启动服务的路由、iptables 链或状态文件；
  - `RootTunService` 暴露 `awaitStopped()` 供 `ServiceTransitions.stopEverythingLocked()` 等待完整退服，`onDestroy()` 传入 `expectedGeneration` 防止滞后线程误杀新实例；`onBind()` 探活恢复纳入 `lifecycleMutex` 并在主线程原子切换状态、尽力恢复前台通知；`ensureIdleModeConsumer()` 加 `idleModeLock` 同步保护；
  - `RootDaemonController.start()` 不再写入无效 `"pid:0"` 状态文件，并在 socket 就绪时重试读取有效 `startTimeTicks`（兼容从 `pidFile` 补读），杜绝成功返回后 `readState()` 判空；
  - `Application.setupLibbox()` 将 `syncCommandSocketPathFromState()` 移出 `setupAccess` 锁外，且改为纯 `LocalSocket` 连通性探测（零 `su` 调用、冷启动不弹窗不阻塞）。
- **修复 `clean_singtun_iptables` 吞掉 `iptables-restore` 失败**（`RootDaemonController.kt`）：当 `${bin}-restore --noflush -w 2` 返回非 0 时自动回退至逐条 `iptables -D` 清理，不再以 `|| true` 静默跳过导致 `sing-box*` 链因 `Too many links` 残留。
- **修复协程取消吞没、VPN/NORMAL 编译与覆写合并边界**（`JsOverrideEngine.kt`、`BoxService.kt`、`RuntimeTunInjector.kt`、`DeclarativePatcher.kt`、`ProfileMerger.kt`）：
  - `QuickJsRuntime.eval()` 将 `TimeoutCancellationException` 转为普通超时异常，`JsOverrideEngine.executeScript()` / `extractScriptOptions()` 正确重抛 `CancellationException`；
  - `RuntimeTunInjector.inject()` 在 `ServiceMode.NORMAL` 下跳过 TUN 段落但保留 DNS/Route/Dialer 显式调参，并给 `injectVpnHttpProxy()` 生成的 `narabox-mixed-in` 增加 tag 去重；`BoxService` 新增 `hasLegacyGvisorStack()`，VPN 快路径仅在配置含旧版 `stack: "gvisor"`/`"mixed"` 时触发自动迁移（其余配置继续原样零改动透传）；
  - `DeclarativePatcher` 修复 `{"tag": null}` 误触发按 tag 合并及目标段缺失时 `_delete`/`_replace` 控制字段泄漏；`ProfileMerger` 修复无分组时默认 `"proxy"` selector 撞名冲突，并补齐 `ntp.detour` 重映射。
- **修复多用户列表误清空、切模式中途取消、非原子写入与到期时间展示**（`PerAppProxyScreen.kt`、`RootPackageResolver.kt`、`ServiceSettingsScreen.kt`、`OverrideListScreen.kt`、`ProfilesCard.kt`、`DashboardViewModel.kt`、`EditProfileViewModel.kt`、`OverrideManager.kt`、`UpdateProfileWork.kt`、`ktx/Files.kt`）：
  - 新增 `RootPackageResolver.listAllUserPackagesResult()`，`PerAppProxyScreen` 在 Root 多用户查询失败时保留原有 `pkg#userId` 条目；
  - `ServiceSettingsScreen.switchRunMode()` 改用 `ServiceTransitions.scope`（Application 生命周期），避免切模式途中返回页面取消协程；
  - 抽出公共 `File.writeTextAtomically()` 扩展统一覆盖 `DashboardViewModel`、`EditProfileViewModel`、`ProfilesCard`、`OverrideManager`、`UpdateProfileWork`、`RootDaemonController`；
  - `ProfilesCard` 补齐 `subscriptionExpire` 到期日期渲染；`OverrideListScreen` 切换 `disableAllOverrides` 改为触发 `Reload` 而非整服 `Restart`。
- **单测扩展至 76 例**（`BoxServiceTest.kt`、`RootDaemonControllerScriptTest.kt`、`JsOverrideEngineTest.kt`、`DeclarativePatcherTest.kt`、`ProfileMergerTest.kt`、`RuntimeTunInjectorTest.kt`）。

**本地验证结果**
- Go：`gofmt` 输出为空、`go vet ./cmd/sing-box/ ./experimental/naraboxroot/` 通过、`go test -race -count=1 ./experimental/naraboxroot/ ./cmd/sing-box/ ./route/...`（`naraboxroot` 42 例全通过）、`go test -ldflags "-checklinkname=0" ./experimental/libbox/` 通过；无 tag / 默认全 tags / `GOOS=android GOARCH=arm64` 交叉编译全通过。
- 原生库：`./clients/android/scripts/build_core.sh` 重编通过（`libbox.aar` 25 MB、`libbox-legacy.aar` 21 MB、`libboxcore.so` 5.8 KB，`nm -D` 校验 `narabox_run_root` 导出通过）。
- Android：`./gradlew :app:spotlessApply :app:spotlessCheck :app:compileOtherDebugKotlin :app:testOtherDebugUnitTest :app:assembleOtherDebug` 通过（76 项单测 0 失败）；`./gradlew :app:assembleOtherRelease` 成功（输出 `NaraBox-1.15.0-beta.6-arm64-v8a.apk`、`NaraBox-1.15.0-beta.6-universal.apk`，均 34M，含 R8 混淆与签名）。

## 2026-12-25 — 通知 IPC/并发安全、有界日志尾部与同类问题修复

**Android 客户端（`clients/android`）**
- **通知栏渠道创建 IPC 缓存与 `notificationBuilder` 线程安全**（`ServiceNotification.kt`）：增加 `channelCreated` 标志，避免每次 `show()` 重复发起 `NotificationManagerService.createNotificationChannel()` 跨进程 Binder IPC；用 `notificationBuilderLock` 同步保护 `show()`（主线程）与 `updateStatus()`（`CommandClient` 后台协程）对 `notificationBuilder` 与 `lastStatusText` 的并发读写，并在锁内二次校验 `status.value == Status.Started` 防状态竞争。
- **`BoxService.serviceReload0()` 与 `startService()` 配置读取异常保护**（`BoxService.kt`）：为 `File(profile.typed.path).readText()` 增加 `try/catch`，当配置文件在重载瞬间被删或不可读时转为 `stopAndAlert(Alert.EmptyConfiguration, e.message)`，避免未捕获 `FileNotFoundException` 经 `runBlocking` 直接打断 gRPC `serviceReload()`。
- **消除 `RootDaemonController.writeState()` 非原子回退与全量日志读入**（`RootDaemonController.kt`）：`writeState()` 统一复用 `writeFileAtomically()`（移除可能截断文件的 `target.writeText()` 回退）；新增 `readLogTail()` 通过 `RandomAccessFile` 仅读取 `root-stderr.log` 末尾最多 8 KB / 12 行，避免异常退出时将超大日志整体读入内存。
- **单测扩展至 71 例**（`RootDaemonControllerScriptTest.kt`）：新增 `readLogTail` 有界读取单测。

**本地验证结果**
- Android：`./gradlew :app:compileOtherDebugKotlin :app:testOtherDebugUnitTest :app:spotlessCheck` 通过（71 项单测 0 失败）；`./gradlew :app:assembleOtherRelease` 成功（输出 `NaraBox-1.15.0-beta.6-arm64-v8a.apk`、`NaraBox-1.15.0-beta.6-universal.apk`，均 34M，含 R8 混淆与签名）。

## 2026-12-25 — 四次审计实证 bug 全量修复与单测补齐

**Android 客户端（`clients/android`）**
- **修复 `disableAllOverrides` 误跳过网络调优参数**（`BoxService.kt`）：抽出 `shouldSkipCompilation()` 并修正括号逻辑为 `!needEnsureTun && (disableAllOverrides || overridesEmpty) && !hasNonDefaultTuning`，确保“禁用全部覆写”开启时仍保留 MTU、IPv6 开关、DNS 乐观缓存、TFO/MPTCP 等显式调优参数（仅跳过用户覆写脚本/补丁，与 `ConfigCompiler.compile()` 契约一致）。
- **修复 `clean_singtun_iptables` 解析带引号 `iptables -S` 规则失败**（`RootDaemonController.kt`）：改为将 `-A ` 重写为 `-D ` 并优先通过 `${bin}-restore --noflush -w 2` 批量原子删规则，避免 `set -- $line` 拆分带引号参数（如 `--comment "..."`）导致删规则/删链静默失败。
- **补齐 `RootTunService.onBind()` 恢复存活守护进程的状态初始化**（`RootTunService.kt`）：探活命中并置为 `Status.Started` 时同步恢复 `lastProfileName`、注册 Doze `ensureIdleModeConsumer()` 并投递当前空闲态，避免进程重启后 Doze 暂停/唤醒失效或通知栏配置名为空。
- **修复 `DeclarativePatcher` 空数组清空带 `tag` 段失效**（`DeclarativePatcher.kt`）：`shouldMergeByTag()` 增加 `patchArray.isNotEmpty()` 条件（避免 Kotlin `emptyList.all` 恒为 `true`），使 `outbounds: []` 等补丁真正清空目标段，同时 `+outbounds: []` 仍保持原有列表不变。
- **补齐 `ProfileMerger` 级联空分组清理与嵌套 dialer `detour` 重映射**（`ProfileMerger.kt`）：`cleanedGroups` 循环至不动点消除链式悬空分组引用；`remapBaseReferences()` 补齐 `endpoints`（`derp_dialer`/`wireguard_dialer`）与 `services`（`control_dialer`/`tunnel_dialer`）的嵌套 `detour` 重映射。
- **移除非原子文件写入回退**（`OverrideManager.kt`、`UpdateProfileWork.kt`）：`tmp.renameTo(target)` 失败时直接抛错并清理临时文件，不再回退到可能截断目标文件的 `target.writeText()`，与 `RootDaemonController.writeFileAtomically()` 保持一致。
- **单测扩展至 70 例**（新增 `BoxServiceTest.kt`，扩充 `DeclarativePatcherTest.kt`、`RootDaemonControllerScriptTest.kt`、`ProfileMergerTest.kt`）。

**本地验证结果**
- Android：`./gradlew :app:compileOtherDebugKotlin :app:testOtherDebugUnitTest :app:spotlessCheck` 通过（70 项单测 0 失败）；`./gradlew :app:assembleOtherRelease` 成功（输出 `NaraBox-1.15.0-beta.6-arm64-v8a.apk`、`NaraBox-1.15.0-beta.6-universal.apk`，均 34M，含 R8 混淆与签名）。Go 核心未改动，原有 `gofmt`/`go vet`/`go test -race ./experimental/naraboxroot/ ./cmd/sing-box/` 与 `go test -ldflags "-checklinkname=0" ./experimental/libbox/` 均保持通过。

## 2026-12-25 — TUN 资源/功耗深度优化与同类问题专项修复

**Go 核心（`experimental/naraboxroot/`）**
- **默认低开销内存压力感知与 Doze 堆归还**（`run.go`、`service.go`）：当用户未显式开启 `--oom-killer-enabled` 时，自动以仅监控模式（`OOMKillerEnabled=true`、`OOMKillerDisabled=true`、`OOMMemoryLimit=0`，走上游 `policyModeAvailable`）运行，使 `sing-tun` 原生 Go 栈默认即具备 `MemoryPressure` 动态 slab 缩容与负载回落后自动 `FreeOSMemory()`（不设硬限、不杀连接）；用户显式开启 `--oom-killer-enabled` 时完全按用户上限与策略执行；Doze 暂停（`applyPauseLocked(true)`）关停空闲连接后立即调用 `runtimeDebug.FreeOSMemory()` 归还闲置堆页，降低熄屏 RSS 与 `lmkd` 查杀风险。
- **消除重载/回滚阶段双倍 DNS iptables 清理 fork**（`dns_hijack.go`）：`rootDnsHijack` 增加 `cleaned` 标记，在 `applyConfigLocked` 先 `cleanupDnsHijack()` 后再 `setupDnsHijack()` 时跳过 `setup()` 入口的重复全链清理，每次重载/回滚省去 9+ 次多余 `iptables`/`ip6tables` 进程 fork 与断流耗时（首次启动仍执行完整残留清理）。
- **单测扩展至 39 例**（`hardening_test.go`）：新增 `TestRootDnsHijackSkipsRedundantCleanupAfterClean`。

**Android 客户端（`clients/android`）**
- **通知栏省电/零冗余 IPC 与生命周期修复**（`ServiceNotification.kt`）：`updateStatus()` 缓存 `lastStatusText`，网速未变化时跳过 `NotificationManager.notify()` 跨进程 Binder IPC；`start()` 校验 `status.value == Status.Started` 且仅在屏幕点亮（`powerManager.isInteractive`）时立即建立每秒状态流（修复黑屏/开机自启持续后台轮询）；`registerReceiver()` 防重入并使用 `ContextCompat.registerReceiver(..., RECEIVER_NOT_EXPORTED)`；修正空配置名标题兜底由 `"sing-box"` 为 `"NaraBox"`。
- **Root TUN 启动参数、Doze 单次校验与连点重载合并**（`RootDaemonController.kt`、`RootTunService.kt`）：
  - `buildStartCommand()` 仅在 `Settings.oomKillerEnabled == true` 时透传 `--oom-killer-disabled` 与 `--oom-memory-limit`（修复默认关闭时仍误传 50 MB 上限的缺陷）；
  - `setDeviceIdle()` 合并 `/proc/<pid>/stat` 启动时间戳核验与 `kill -USR1/-USR2` 为单次 shell 调用（`buildVerifiedSignalScript`），减少一半 root shell 往返并防 PID 复用误发信号；
  - `RootTunService` 改用 `Channel<Boolean>(Channel.CONFLATED)` 串行发送 Doze 信号并同步启动时初始 Doze 态，合并连点触发的并发重载请求（最多 1 个在途 + 1 个待执行），并在探活恢复的 `Started` 状态再次启动时补调 `notification.start()`；
  - 统一 `writeFileAtomically` 清理失败 `.tmp`。
- **同类状态倒灌、原子写与悬空引用闭环**（`RootTunService.kt`、`BoxService.kt`、`OverrideManager.kt`、`UpdateProfileWork.kt`、`ProfileMerger.kt`）：
  - `RootTunService.startInternal()` 与 `BoxService.startService()` 将“检查 `Status.Starting` + 切 `Status.Started` + 刷新通知”合并至同一 `Dispatchers.Main` 块原子执行，根治异步 `postValue(Status.Started)` 倒灌覆盖 `Status.Stopping` 的竞态；
  - `OverrideManager` 与 `UpdateProfileWork` 改用同目录 `.tmp` + `renameTo` 原子写入（并修复 `UpdateProfileWork` 目标文件缺失时 `readText()` 抛异常的问题）；
  - `ProfileMerger` 丢弃空分组时同步修复或清理指向该分组的 `route.final`。
- **单测扩展至 67 例**（`RootDaemonControllerScriptTest.kt`、`ProfileMergerTest.kt`）：新增 `buildStartCommand`、`buildVerifiedSignalScript` 与 `route.final` 悬空清理 3 项单测。

**本地验证结果**
- Go：`gofmt` 为空、`go vet ./cmd/sing-box/ ./experimental/naraboxroot/` 通过、`go test -race -count=1 ./experimental/naraboxroot/ ./cmd/sing-box/ ./route/...`（`naraboxroot` 39 例全通过）、`go test -ldflags "-checklinkname=0" ./experimental/libbox/` 通过；无 tag / 默认全 tags / `GOOS=android GOARCH=arm64` 交叉编译全通过。
- 原生库：`./clients/android/scripts/build_core.sh` 重编通过（`libbox.aar` 25 MB、`libbox-legacy.aar` 21 MB、`libboxcore.so` 5.8 KB，`nm -D` 校验 `narabox_run_root` 导出通过）。
- Android：`./gradlew :app:spotlessCheck :app:compileOtherDebugKotlin :app:testOtherDebugUnitTest :app:assembleOtherDebug` 通过（67 项单测 0 失败）；`:app:assembleOtherRelease` 成功（见下方构建记录）。

## 2026-12-25 — 三次深度审计与实证缺陷全量修复

**Go 核心（`experimental/naraboxroot/`）**
- **消除 `command.sock` 并发 `umask(0o117)` 权限破坏竞态**（`run.go`）：将 `bindCommandSocket` 提前到 `StartOrReloadService` 之前的单线程阶段并绑定在暂存路径 `command.sock.tmp`，待核心启动、DNS 劫持与 `grpcServer.Serve` 就绪后再原子 `os.Rename` 发布至 `command.sock`（在并发测试中已实证 `umask(0o117)` 会剥离并发 `MkdirAll` 的目录执行位引发 `permission denied`）；启动期收到 `SIGINT`/`SIGTERM` 时走完整 `failCleanup` 并返回 `nil`（优雅退出码 0）。
- **Doze 信号合并与重载状态同步**（`run.go`、`service.go`）：取消容量有限的 `pauseChan` 丢弃新信号的问题，改用 `pendingPause` + 单槽合并通知通道，启动期间到达的 `SIGUSR1`/`SIGUSR2` 在 `startupDone` 后立即补执行；`DevicePause()`/`DeviceWake()` 接入 `reloadMu` 串行保护，并在 `applyConfigLocked` 切换新实例后同步维持 Doze 暂停态。
- **旧版 TUN 地址字段兼容与 IPv4-mapped IPv6 规范化**（`dns_config.go`）：`parseRootDnsConfigForOS` 同步兼容 deprecated 的 `inet4_address`/`inet6_address`，并对解析出的前缀与 `dns_address` 执行 `.Unmap()`，避免 `::ffff:x.x.x.x` 误判为 IPv6。
- **单测扩展至 38 例**（`hardening_test.go`）：新增 `TestStagedUnixSocketRenamePublishesAcceptingListener`、`TestParseRootDnsConfigLegacyInetAddressesAndUnmap`，并扩展 `TestDevicePauseAndWakeSafeWithNilService` 验证 `desiredPaused` 状态同步。

**Android 客户端（`clients/android`）**
- **Root TUN 停止/重载竞态与无目标误清理修复**（`RootDaemonController.kt`、`RootTunService.kt`）：
  - `stopInternal()` 仅在实际存在目标进程或磁盘残留状态时执行 `runResidualCleanupShell` 与 `chown -h -R`（避免编译失败等未启动场景误触全局 `sing-box` 清理），并同步清理 `command.sock.tmp`；
  - 停止轮询与 `SIGKILL` 前当 `startTimeTicks > 0` 时校验 `isProcessAlive(target)` 防止 PID 复用误杀；
  - 新增 `stopping` 原子标记，`reload()` 在停止并发发生时不回写已删除的 `runtime-root.json`，`RootTunService.reloadService()` 在停止态下不误弹错误弹窗；
  - Magisk 开机脚本（抽出 `buildBootScript`）增加 `|| am startservice` 降级，兼容 `otherLegacy`（API 23–25）。
- **VPN 重叠包名差集与多用户选择保留**（`VpnPackagePolicy.kt`、`PerAppProxyScreen.kt`）：`VpnPackagePolicy.resolve` 在 `include` 与 `exclude` 重叠时先计算差集 `include - exclude`（仅当差集非空时采用，避免反转为全局代理）；`PerAppProxyScreen` 在 VPN 模式下不再把 Root TUN 保存的副用户条目（`pkg#userId`）标为缺失或于保存时覆盖清空。
- **旧版 TUN 字段规范化、单对象鉴权代理与空白共享接口修复**（`RuntimeTunInjector.kt`、`HTTPClient.kt`）：`RuntimeTunInjector` 统一将旧版 `inet4_*`/`inet6_*` 迁移合并至 `address`/`route_address`/`route_exclude_address` 后再执行 IPv6/非法前缀过滤；空白 `sharedInterfaces` 不再误注入 `include_interface: ["lo"]`；`injectVpnHttpProxy` 与 `HTTPClient.resolveLocalProxyEndpoint` 均兼容 sing-box 单对象 `users` 鉴权字段，不再误复用带认证端口。
- **覆写与合并引擎修复**（`ProfileMerger.kt`、`JsOverrideEngine.kt`、`DeclarativePatcher.kt`）：`ProfileMerger` 对链式代理（`detour`）按递归解析后的上游节点指纹计算去重，避免同名不同落地误合并并允许异名同链去重，同时在丢弃空分组时清理其他分组对其的悬空引用；`JsOverrideEngine` 将 `console`/`deepMerge` 隔离在外层闭包参数，允许用户脚本顶层 `const console`/`let deepMerge` 而不触发 `SyntaxError`；`DeclarativePatcher.combineArray` 剥离 `_replace` 并执行 `_delete`。
- **UI 并发、状态持久化与死参数清理**（`ProfilesCard.kt`、`ScriptOptionsSheet.kt`、`EditOverrideScreen.kt`、`ServiceSettingsScreen.kt`、`Navigation.kt`、`MainActivity.kt`）：`ProfilesCard` 合并配置改按实际勾选顺序确定基准并支持列表滚动；`ScriptOptionsSheet` 引入递增版本号跳过乱序落盘的过期快照；`EditOverrideScreen` 用 `rememberSaveable` 保护未保存代码与导入草稿防配置变更丢失，且调试编译改为 `RootPackageResolver.resolveUidsForStart` 对齐运行期校验；移除 `ServiceSettingsScreen` 未使用的 `serviceConnection` 参数。
- **单测扩展至 64 例**：新增 `VpnPackagePolicyTest`、`RootDaemonControllerScriptTest`、`RuntimeTunInjectorTest`、`ProfileMergerTest`、`DeclarativePatcherTest`、`JsOverrideEngineTest` 6 项回归测试。

**本地验证结果**
- Go：`gofmt` 为空、`go vet ./cmd/sing-box/ ./experimental/naraboxroot/` 通过、`go test -race -count=1 ./experimental/naraboxroot/ ./cmd/sing-box/ ./route/...`（`naraboxroot` 38 例全通过）、`go test -ldflags "-checklinkname=0" ./experimental/libbox/` 通过；无 tag / 默认全 tags / `GOOS=android GOARCH=arm64` 交叉编译全通过。
- 原生库：`./clients/android/scripts/build_core.sh` 重编通过（`libbox.aar` 25 MB、`libbox-legacy.aar` 21 MB、`libboxcore.so` 5.8 KB，`nm -D` 校验 `narabox_run_root` 导出通过）。
- Android：`./gradlew :app:spotlessApply :app:spotlessCheck :app:compileOtherDebugKotlin :app:testOtherDebugUnitTest :app:assembleOtherDebug` 通过（64 项单测 0 失败）；`:app:assembleOtherRelease` 成功（见下方构建记录）。

## 2026-12-25 — TUN 资源/功耗/吞吐优化与同类缺陷修复

**Go 核心（`experimental/naraboxroot/`、`cmd/sing-box/cmd_narabox_root.go`）**
- **接入 OOMKiller 与软内存上限**（`run.go`、`cmd_narabox_root.go`）：新增 `--oom-killer-enabled`、`--oom-killer-disabled`、`--oom-memory-limit` 参数，设置 `debug.SetMemoryLimit(oomkiller.RuntimeMemoryLimit(...))` 并透传至 `daemon.NewStartedService`，使 `sing-tun` 原生 Go 栈获得 `MemoryPressure` 动态缓冲缩容能力。
- **Android Doze 休眠联动**（`run.go`、`service.go`）：监听 `SIGUSR1`/`SIGUSR2` 并实现 `DevicePause()`（`CloseIdleConnections` + `PauseManager().DevicePause()`）与 `DeviceWake()`，零上游 proto/FFI 改动补齐待机功耗优化。
- **低开销缓存 PID 看门狗**（`sys.go`）：`hasProcessWithUIDProc` 缓存上次命中的 App PID，热路径仅 1 次 `syscall.Stat`（0 堆分配），回退扫描改为无排序 `Readdirnames(-1)`，巡检间隔调为 `10s`（3 次连续丢失即停服）。
- **`iptables-restore --noflush` 原子批处理**（`dns_hijack.go`）：优先使用同目录 `iptables-restore`/`ip6tables-restore --noflush -w 2` 一次原子提交整条自定义链（失败或缺失自动回退逐条 `iptables`），大幅降低启动/重载耗时并根治多排除应用触发 `8s` 安装预算超时的问题。
- **单测扩展至 33 例**（`hardening_test.go`）：新增 `TestApplyChainStepsUsesIptablesRestoreAtomicallyAndFallsBack`、`TestHasProcessWithUIDProcCachesCurrentProcessPID`、`TestDevicePauseAndWakeSafeWithNilService`。

**Android 客户端（`clients/android`）**
- **移除不可用 gVisor/Mixed 栈并自动迁移旧配置**（`ServiceSettingsScreen.kt`、`RuntimeTunInjector.kt`）：移除无 `with_gvisor` 构建下必然失败的 `mixed`/`gvisor` 选项，`RuntimeTunInjector` 对历史保存或配置内的 `mixed`/`gvisor` 自动迁移至原生 Go 栈；同步保留“纯选项弹窗仅取消、可填写项弹窗取消+好双按钮”的一致交互风格，并为弹窗 `remember` 补齐状态 key。
- **Root TUN `multi_queue` 与 OOM/Doze/启动路径优化**（`SettingsKey.kt`、`Settings.kt`、`RuntimeTunInjector.kt`、`RootTunService.kt`、`RootDaemonController.kt`、`ServiceSettingsScreen.kt`、`EditOverrideScreen.kt`）：新增 Root TUN 原生 Go 栈专属 `tunMultiQueue` 开关（`system` 栈下自动禁用并剥离）；`RootDaemonController` 透传 OOM 参数、提供 `setDeviceIdle`（`SIGUSR1`/`SIGUSR2`）、用 Java 权限 API 替代 `su chmod 600`、跳过无残留时的多余清理以及 `SIGTERM` 优雅退出后的重复全量 `chown`/残留脚本。
- **同类生命周期与缓存缺陷修复**（`BoxService.kt`、`RootClient.kt`、`MainActivity.kt`、`DashboardViewModel.kt`、`AppChangeReceiver.kt`、`RootPackageResolver.kt`）：`BoxService.onStartCommand` 在非 `Stopped` 窗口期始终补调 `notification.show(...)` 满足 Android 12+ 前台契约，`stopAndAlert()` 清理 `VPNService.activeHttpProxy`；`RootClient.checkRootAvailable()` 复用健康缓存 Root Shell 避免每次启动拆毁重建；`MainActivity.startService0()` 增加 12s Root 检查超时，`restartServiceForApplyChange()` 增加 15s 超时并联动 `ServiceTransitions.stopEverything`；`DashboardViewModel.applySelectedProfile()` 停服等待上限由 3s 提升至 12s；`AppChangeReceiver` 同步失效 `RootPackageResolver` 缓存。
- **单测扩展至 58 例**（`RuntimeTunInjectorTest.kt`）：新增 `legacy gvisor and mixed stacks migrate to native go stack and multiQueue applies only on ROOT_TUN go stack`。

**本地验证结果**
- Go：`gofmt` 通过、`go vet` 通过、`go test -race -count=1 ./experimental/naraboxroot/ ./cmd/sing-box/ ./route/...`（`naraboxroot` 33 例全通过）、`go test -ldflags "-checklinkname=0" ./experimental/libbox/` 通过；无 tag / 全 tag / `GOOS=android GOARCH=arm64` 交叉编译全通过。
- 原生库：`./clients/android/scripts/build_core.sh` 重编通过（`libbox.aar` 25 MB、`libbox-legacy.aar` 21 MB、`libboxcore.so` 5.8 KB，`nm -D` 校验 `narabox_run_root` 导出通过）。
- Android：`./gradlew :app:spotlessApply :app:spotlessCheck :app:compileOtherDebugKotlin :app:testOtherDebugUnitTest :app:assembleOtherDebug` 通过（58 项单测 0 失败）；`:app:assembleOtherRelease` 成功（见下方构建记录）。

## 2026-12-25 — 二次深度审计全量修复（生命周期、1.15 引用兼容、安全加固与 UI 并发）

**Go 核心（`experimental/naraboxroot/`）**
- **Unix Socket 符号链接 TOCTOU 加固**（`run.go`）：抽出 `bindCommandSocket`，使用 `unix.Umask(0o117)` 原子创建 `0660` 权限的 `command.sock`，配合 `os.Lstat` 校验 `ModeSocket` 与 `lchown` 设属主，移除跟随符号链接的 `os.Chown`/`os.Chmod`。
- **服务端重载超时与停止期跳过回滚**（`service.go`）：`ServiceReload` 附加默认 `40s` 服务端超时预算（`reloadTimeout`），避免无 gRPC deadline 的阻塞客户端无限挂起；`reportReloadFailure` 与 `rollbackConfigLocked` 在 `h.stopping.Load()` 为真时仅清理 DNS 劫持并返回 `os.ErrClosed`，不再在退服过程中尝试重启 `lastGoodConfig`。
- **单测扩展至 30 例**（`hardening_test.go`）：新增 `TestBindCommandSocketCreates0660AndUsesLchown`、`TestRollbackConfigLockedSkipsRestartWhenStopping`、`TestServiceReloadEnforcesServerTimeout`。

**Android 客户端（`clients/android`）**
- **Root TUN 生命周期与前台契约修复**（`RootTunService.kt`）：新增 `startedBySelf` 区分“本实例启动”与“仅绑定/探活恢复”，避免未启动绑定实例解绑销毁（如 `ROOT_TUN -> VPN` 切换或关闭主界面）误触后台 `su` 残留清理或误杀已运行守护进程；`onStartCommand` 在 `Stopping`/`Started`/`Starting` 状态下同样调用 `notification.show(...)` 满足 Android 12+ 前台服务 5 秒契约，取消/告警清理路径包裹 `NonCancellable`。
- **守护进程启动取消、重载超时与残留清理加固**（`RootDaemonController.kt`）：`start()` 早期取消或 `ticks == 0` 窗口通过 `fallbackPid` 兜底终止新进程；`reload()` 将 `TimeoutCancellationException` 转为显式 `Result.failure` 汇报 UI 且仅在未成功时恢复磁盘旧配置；`buildResidualCleanupScript` 增加 `set -f` 防通配符展开，并在 `includeSharedSingTun = true` 时补充清理自定义 `iproute2_table_index` 与 `sing-tun` `auto_redirect` 的 `pref 1` 策略路由规则。
- **分应用卸载防锁死与旧 API 兼容**（`RootPackageResolver.kt`、`PerAppProxyScreen.kt`）：新增模式感知的 `resolveUidsForStart`（排除模式忽略已卸载包，包含模式仅当全部目标缺失时阻断），补 `pm list packages -U` 兼容回退并加锁保护缓存写入；`PerAppProxyScreen` 展示已卸载/不可用条目提示并支持一键清理。
- **sing-box 1.15 `OutboundReference` 补齐与 `routing_mark` 深度清理**（`RuntimeTunInjector.kt`、`ProfileMerger.kt`）：`applyDialerOptions` 与 `applyRootBypassDirect` 兼容对象形式 `detour`/`outbound`；`stripRoutingMarks` 覆盖 `services`、`ntp`、`endpoints[].derp_dialer/wireguard_dialer`、`services[].control_dialer/tunnel_dialer` 与 `inbounds[].tls.acme` 并在最终写回 `inbounds` 后执行；`injectVpnHttpProxy` 规范化 `"[::1]"`；`ProfileMerger` 在保留对象形式分组引用、重映射 `endpoints`/`http_clients`/`services` `detour` 的同时防止已有分组退化为空 `outbounds`。
- **VPN 低版本路由回归与代理更新修复**（`VPNService.kt`、`HTTPClient.kt`）：API < 33 仅在 `routeRange` 非空且全部非法时才回退默认路由（不再覆盖显式空路由排除）；`activeHttpProxy` 在 Android < 10 上同样记录；`HTTPClient` 重定向校验强制限制 `http`/`https` 并拒绝 `https -> http` 降级。
- **UI 并发安全、防重入与引导补全**（`OverrideListScreen.kt`、`EditOverrideScreen.kt`、`ScriptOptionsSheet.kt`、`ServiceSettingsScreen.kt`、`ProfilesCard.kt`、`EditProfileScreen.kt`、`OverrideItem.kt`）：新增 `OverrideItem.copy()`，消除 IO 线程原地修改 Compose 状态与排序越界风险；`EditOverrideScreen` 保存加 `isSaving` 防双击、全量 `runCatching` 保护，调试预览在 VPN 模式下补齐 `ensureTunInbound = true`；`ScriptOptionsSheet` 用 `Mutex` 串行化开关写库；`ServiceSettingsScreen` 切回 VPN 模式时自动清理已开启的 Magisk 开机脚本；`ProfilesCard` 合并失败自动删除孤儿文件并提示基准配置规则；`EditProfileScreen` 为“通过代理更新”补充流量头解析说明；同步修正 `build_core.sh` / `README.md` 的 `otherLegacy minSdk 23` 注释。

**本地验证结果**
- Go：`gofmt` 通过、`go vet ./cmd/sing-box/ ./experimental/naraboxroot/` 通过、`go test -race -count=1 ./experimental/naraboxroot/ ./cmd/sing-box/ ./route/...`（`naraboxroot` 30 例全通过）、`go test -ldflags "-checklinkname=0" ./experimental/libbox/` 通过；无 tag / 默认全 tags / `GOOS=android GOARCH=arm64` 交叉编译全通过。
- 原生库：`./clients/android/scripts/build_core.sh` 重编通过（`libbox.aar` 25 MB、`libbox-legacy.aar` 21 MB、`libboxcore.so` 5.8 KB，`nm -D` 校验 `narabox_run_root` 导出通过）。
- Android：`./gradlew :app:spotlessApply :app:spotlessCheck :app:compileOtherDebugKotlin :app:testOtherDebugUnitTest :app:assembleOtherDebug` 通过（57 项单测 0 失败）；`:app:assembleOtherRelease` 成功（见下方构建记录）。

## 2026-12-25 — 核心架构合并瘦身（APK 60MB → 33.8MB）、单测补全与规范对齐

**包体积瘦身与架构统一（APK -40.9%、解压占用 -45.4%）**
- **合并双份 Go 核心**：将 `narabox-root` 实现抽离至共享包 `experimental/naraboxroot/`（`cmd/sing-box/cmd_narabox_root.go` 精简为薄 cobra 入口）；通过 `experimental/libbox/narabox_root_android.go` 与 `cgo_export_android.go` 在 `libbox.so` 中导出 `narabox_run_root` C 符号（零 FFI 绑定改动）；新增 5.8 KB 轻量 C 启动器 `clients/android/scripts/narabox_launcher.c` 替代原 62.7 MB 独立 `libboxcore.so`，并移除 `RootTunService` 中不再需要的 NaiveProxy 硬拦截（`other`/`play` 渠道 Root TUN 现共享 `libbox.so` 原生能力）。
- **移除 `with_gvisor` 对齐上游 `v1.15.0-beta.6`**：`experimental/libbox/ffi.json` 的 `build.tags` 恢复与上游完全一致（仅保留 `${NDK_VERSION}` 变量），`libbox.so` 原始体积从 68.38 MB 降至 64.55 MB。
- **Android 打包资源压缩**：`clients/android/app/build.gradle.kts` 的 `release` 启用 `isShrinkResources = true` 并排除重复 `META-INF/**/LICENSE*`、`META-INF/AL2.0`、`META-INF/LGPL2.1`、`DebugProbesKt.bin`（`resources.arsc` 从 3.85 MB 降至 2.90 MB）。

**规范对齐与单元测试补全**
- **Go 风格对齐 `.golangci.yml`**：补齐 3 组 `gci` import 组间空行、`for range maxChainDeletePasses` 对齐 `modernize`；消除全局 `naraboxUID` 变量改为 `Options`/`handler.appUID` 字段传递。
- **Go 单测扩展至 27 例**（`experimental/naraboxroot/`）：新增 `parseUIDListAndRanges` 非法/十六进制、`parseOptionalMark`、`findTunLink` IP 回退、`setupIPv6Nat` 失败降级/IPv6-only 跳过、`runAppUIDWatchdog` 连续 3 次与恢复复位、`applyConfigLocked` 清理期取消恢复 `lastGoodConfig`、`RunArgs` 参数/版本校验。
- **Android 风格清理与单测扩展至 49 例（11 个测试类）**：抽出 `RootDaemonController.buildResidualCleanupScript` 纯函数并新增 `RootDaemonControllerScriptTest`；新增 `JsOverrideEngineTest`、`HTTPClientTest`；补齐 `DeclarativePatcherTest`（`_replace`/`key-force`/`key-end`/`-key: false`）与 `YamlJsonCodecTest`（YAML 往返与非对象根拒绝）；统一 `OverrideImportHelperTest` 反引号命名；清理 `PerAppProxyScreen` 全限定类名与 `ServiceTransitions.prepareNonRootStart` 冗余探针分支。
- **规范文档同步**：更新 [AI_AGENT_GUIDE.md](AI_AGENT_GUIDE.md)、[README.md](README.md)、[root-tun.md](root-tun.md)、[android.md](android.md) 固化全部防回归铁律与新架构说明。

**本地验证结果**
- Go：`gofmt` 通过、`go vet ./cmd/sing-box/ ./experimental/naraboxroot/` 通过、`go test -race -count=1 ./experimental/naraboxroot/ ./cmd/sing-box/ ./route/...`（27 例全通过）、`go test -ldflags "-checklinkname=0" ./experimental/libbox/` 通过；无 tag / 默认全 tags / `GOOS=android GOARCH=arm64` 交叉编译全通过。
- 端到端冒烟：在宿主机 Linux 以 `-buildmode=c-shared` + `narabox_launcher.c` 实测 `version`、缺参退出码 1、启动监听 `command.sock` + `/proc/<pid>/cmdline` 含 `narabox-root` + `SIGTERM` 优雅清理退出（`RC=0`）全部通过。
- 原生库：`./clients/android/scripts/build_core.sh` 通过（`libbox.aar` 25 MB、`libbox-legacy.aar` 21 MB、`libboxcore.so` 5.8 KB，且 `nm -D` 校验 `narabox_run_root` 符号导出成功）。
- Android：`./gradlew :app:spotlessApply :app:spotlessCheck :app:compileOtherDebugKotlin :app:testOtherDebugUnitTest :app:assembleOtherDebug` 通过（49 项单测 0 失败）；`:app:assembleOtherRelease` 成功（见下方构建记录）。

## 2026-12-25 — `feat/android-1.15.0-beta.6` 定制代码深度审计与全量修复

围绕 Go 核心（`narabox-root`）与 Android 子模块（Root TUN、覆写流水线、VPN 兼容、UI 并发）完成逐文件审查，确认并修复 12 处缺陷：

**Go 核心（`cmd/sing-box/*narabox*`）**
- **重载取消与回滚 DNS 劫持一致性**（`narabox_root_service.go`）：`applyConfigLocked` 入口先判 `ctx.Err()` 再拆除 DNS 劫持，避免已取消的 gRPC 请求误清活动规则；若在 `cleanupDnsHijack()` 期间被取消且非停止态，自动用 `h.ctx` 恢复 `lastGoodConfig` 的 DNS 劫持；`rollbackConfigLocked` 在无 `lastGoodConfig` 或回滚启动失败关闭服务前统一清理 DNS 劫持，避免残留新配置规则。
- **IPv6 超时清理与 `auto_redirect` 阻断链对齐**（`narabox_root_dns_hijack.go`）：IPv6 阶段因 `ctx` 超时/取消失败前调用 `r.cleanup()`，避免残留半安装的 IPv4 规则/路由；`auto_redirect` 阻断分支的 `enableTProxy` 改为按 `cfg.tunAddr6.IsValid()` 判定（匹配 `sing-tun` 的 `enableIPv6` / `tproxyEnabled()`，修复双栈 TUN + 仅 IPv4 `dns_address` 漏豁免 `tproxyMark` 的问题）；`setupIPv6Block` 补齐 `fe80::/10`、`ff00::/8` 豁免。
- **路径与软链加固**（`cmd_narabox_root.go`、`narabox_root_dns_hijack.go`）：`--temp-dir` 与 `--pid-file` 在 `os.Chdir(working-dir)` 前转为绝对路径；`saveRulesFile()` 写 `.tmp` 改用 `O_NOFOLLOW` + regular file 校验（`writeRegularFileNoFollow`），与锁/PID 文件安全基线对齐。

**Android 客户端（`clients/android`）**
- **路由前缀清洗误伤修复**（`RuntimeTunInjector.kt`）：拆分为 `isInvalidInterfaceOrDnsAddress`、`isInvalidRouteAddress`、`isInvalidRouteExcludeAddress`，保留 `route_address` 中合法的 `0.0.0.0/0`、`0.0.0.0/1`、`::/0`、`::/1` 与 `route_exclude_address` 中的 `0.0.0.0/8`，仅过滤 loopback 及非法主机未指定地址。
- **ROOT_TUN UID 与 `routing_mark` 清理补全**（`RuntimeTunInjector.kt`）：启用 `perAppEnabled` 时同步清除 profile 残留的 `include_uid_range`/`exclude_uid_range`/`include_android_user`；`auto_redirect=true` 时清理范围从 `outbounds` 扩展至 `endpoints`、`dns.servers`、`http_clients`。
- **残留清理脚本修复**（`RootDaemonController.kt`）：修复 `rm -f` 中 `${'$'}{rulesPath}.tmp` 误展开为 `.tmp` 的 shell 语法缺陷（改为 Kotlin 侧 `shellQuote` 拼接）；修复 `clean_singtun_iptables` 漏匹配 `-j sing-box-*` 钩子跳转及链间互引用 `-X` 失败问题（改为匹配 `sing-box(-...)?` 并两阶段先全量 `-F` 再全量 `-X`）。
- **多用户 UID 逗号解析与工作空间展示**（`RootPackageResolver.kt`、`PerAppProxyScreen.kt`）：修复 `parsePackageListOutput` 按 `,` 截断 `cmd package list packages --user all -U` 多 UID 输出导致双开/工作空间应用无法解析的问题；为仅安装于副用户的包补充 fallback 展示项。
- **Root TUN 服务生命周期与探活修复**（`RootTunService.kt`、`ServiceTransitions.kt`）：`onStartCommand` 每次启动重置 `stoppedIntentionally = false`（修复绑定复用实例后 `onDestroy` 漏停守护进程），并确保 `Settings.dataStore.initialize()` 与 `Application.application.setupLibbox()` 先行完成（覆盖 Magisk 开机自启冷启动）；`ServiceTransitions.awaitLibboxStoppedInternal` 探测前清除 `root-tun` socket override，避免探测错 socket。
- **VPN 覆写兜底、本地代理更新与合并器加固**（`BoxService.kt`、`VPNService.kt`、`HTTPClient.kt`、`ProfileMerger.kt`）：VPN 模式进入 `ConfigCompiler` 后始终以 `ensureTunInbound = true` 保底（覆写删除 `tun` 时自动补回）；`VPNService` 暴露 `activeHttpProxy` 供 `HTTPClient.resolveLocalProxyEndpoint` 在开启 `tunAppendHttpProxy` 时直接命中；`ProfileMerger` 避免无 proxy 节点时生成空 `selector`、递归规范化嵌套 JSON key 去重，并支持 `v1.15.0-beta.6` 对象形式参数化 `OutboundReference`。
- **UI 并发与远程覆写刷新校验**（`ServiceSettingsScreen.kt`、`ScriptOptionsSheet.kt`、`OverrideListScreen.kt`）：模式切换加 `isSwitchingMode` 防重入锁；`ScriptOptionsSheet` 在主线程做 `optionValues.toMap()` 快照后再切 IO 保存；远程覆写刷新补非空与 2MB 大小上限校验，开关切换避免原地修改列表项。

**回归测试与本地验证结果**
- Go：`gofmt` 为空、`go vet ./cmd/sing-box/` 通过、`go test -race -count=1 ./cmd/sing-box/ ./route/...` 通过（新增 pre-cancel/rollback/IPv6 超时清理/双栈 TPROXY mark/rules.tmp 软链 5 项测试）、`go test -ldflags "-checklinkname=0" ./experimental/libbox/` 通过；无 tag、全 tag、`GOOS=android GOARCH=arm64` 交叉编译全通过。
- 原生库：`./clients/android/scripts/build_core.sh` 重编 `libbox.aar`、`libbox-legacy.aar`、`jniLibs/arm64-v8a/libboxcore.so` 成功。
- Android：`./gradlew :app:spotlessApply :app:spotlessCheck :app:compileOtherDebugKotlin :app:testOtherDebugUnitTest :app:assembleOtherDebug` 通过（40 项单元测试全通过，新增逗号多 UID、路由前缀保留、UID range/`routing_mark` 清理、空 selector/参数化引用合并、VPN 覆写删 TUN 兜底用例）；`:app:assembleOtherRelease` 成功（详见下方 Release 构建记录）。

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

### 2026-12-25 — `assembleOtherRelease`（1.15.0-beta.6 / versionCode 765，TUN 资源功耗优化与同类缺陷修复版）

- 命令：`cd clients/android && ./gradlew :app:assembleOtherRelease -Dorg.gradle.jvmargs="-Xmx3072m -XX:MaxMetaspaceSize=1024m" --max-workers=2`（BUILD SUCCESSFUL，4m28s；含 R8 `minifyOtherReleaseWithR8`、`lintVitalOtherRelease`、`packageOtherRelease`）。
- 产物目录：`clients/android/app/build/outputs/apk/other/release/`
  - `NaraBox-1.15.0-beta.6-arm64-v8a.apk` — **35,461,227 bytes**（33.82 MiB），SHA-256 `970b96ec550f5f28902b8d80429676d85a99ec8dc6f1a70722c032ef3806d4bb`
  - `NaraBox-1.15.0-beta.6-universal.apk` — 同内容（仅 arm64 ABI），SHA-256 同上
- 原生库：已随本次 Go 核心优化通过 `./clients/android/scripts/build_core.sh` 重新编译并校验 `narabox_run_root` 导出（NDK 30.0.16248370）。

### 2026-12-25 — `assembleOtherRelease`（1.15.0-beta.6 / versionCode 765，三次深度审计全量修复版）

- 命令：`cd clients/android && ./gradlew :app:assembleOtherRelease -Dorg.gradle.jvmargs="-Xmx3072m -XX:MaxMetaspaceSize=1024m" --max-workers=2`（BUILD SUCCESSFUL，6m28s；含 R8 `minifyOtherReleaseWithR8`、`lintVitalOtherRelease`、`packageOtherRelease`）。
- 产物目录：`clients/android/app/build/outputs/apk/other/release/`
  - `NaraBox-1.15.0-beta.6-arm64-v8a.apk` — **35,458,951 bytes**（33.82 MiB），SHA-256 `383586f69840f4bcc21f8b34edadd69fa6eebece55a496e8f4ed81a25d31cfa0`
  - `NaraBox-1.15.0-beta.6-universal.apk` — 同内容（仅 arm64 ABI），SHA-256 同上
- 原生库：已随本次 Go 核心修复通过 `./clients/android/scripts/build_core.sh` 重新编译并校验 `narabox_run_root` 导出（NDK 30.0.16248370）。

### 2026-12-25 — `assembleOtherRelease`（1.15.0-beta.6 / versionCode 765，TUN 性能优化与同类缺陷修复版）

- 命令：`cd clients/android && ./gradlew :app:assembleOtherRelease -Dorg.gradle.jvmargs="-Xmx3072m -XX:MaxMetaspaceSize=1024m" --max-workers=2`（BUILD SUCCESSFUL，6m20s；含 R8 `minifyOtherReleaseWithR8`、`convertShrunkResourcesToBinaryOtherRelease`、`optimizeOtherReleaseResources`、`lintVitalOtherRelease`）。
- 产物目录：`clients/android/app/build/outputs/apk/other/release/`
  - `NaraBox-1.15.0-beta.6-arm64-v8a.apk` — **35,453,591 bytes**（33.81 MiB），SHA-256 `8a4c5364dd02f3553733628e88ab3bf8c6b089246b734b0a6d75f2944549b63b`
  - `NaraBox-1.15.0-beta.6-universal.apk` — 同内容（仅 arm64 ABI），SHA-256 同上
- 原生库：已随本次 Go 核心优化通过 `./clients/android/scripts/build_core.sh` 重新编译并校验 `narabox_run_root` 导出（NDK 30.0.16248370）。

### 2026-12-25 — `assembleOtherRelease`（1.15.0-beta.6 / versionCode 765，二次审计全量修复版）

- 命令：`cd clients/android && ./gradlew :app:assembleOtherRelease -Dorg.gradle.jvmargs="-Xmx3072m -XX:MaxMetaspaceSize=1024m" --max-workers=2`（BUILD SUCCESSFUL，6m04s；含 R8 `minifyOtherReleaseWithR8`、`convertShrunkResourcesToBinaryOtherRelease`、`optimizeOtherReleaseResources`、`lintVitalOtherRelease`）。
- 产物目录：`clients/android/app/build/outputs/apk/other/release/`
  - `NaraBox-1.15.0-beta.6-arm64-v8a.apk` — **35,449,007 bytes**（33.81 MiB），SHA-256 `393114fa8b9cc35534468def75e4240a40c43e330415999b64400a4d816b2524`
  - `NaraBox-1.15.0-beta.6-universal.apk` — 同内容（仅 arm64 ABI），SHA-256 同上
- 原生库：已随本次 Go 核心修复通过 `./clients/android/scripts/build_core.sh` 重新编译并校验 `narabox_run_root` 导出（NDK 30.0.16248370）。

### 2026-12-25 — `assembleOtherRelease`（1.15.0-beta.6 / versionCode 765，核心合并瘦身版）

- 命令：`cd clients/android && ./gradlew :app:assembleOtherRelease -Dorg.gradle.jvmargs="-Xmx3072m -XX:MaxMetaspaceSize=1024m" --max-workers=2`（BUILD SUCCESSFUL，6m16s；含 R8 `minifyOtherReleaseWithR8`、`convertShrunkResourcesToBinaryOtherRelease`、`optimizeOtherReleaseResources`、`lintVitalOtherRelease`）。
- 产物目录：`clients/android/app/build/outputs/apk/other/release/`
  - `NaraBox-1.15.0-beta.6-arm64-v8a.apk` — **35,443,903 bytes**（33.80 MiB，较上一版 59.99 MB 减少 **24.54 MB / -40.9%**；解压总大小从 151.07 MB 降至 **82.50 MB / -45.4%**），SHA-256 `e42f72c54c7e745b9e97ad10914b1707da2cb5098df16600a31b418f6aab72cb`
  - `NaraBox-1.15.0-beta.6-universal.apk` — 同内容（仅 arm64 ABI），SHA-256 同上
- 原生库校验：`lib/arm64-v8a/libbox.so`（64,554,288 bytes，导出 `narabox_run_root`）与 `lib/arm64-v8a/libboxcore.so`（5,872 bytes，Android 23+ PIE 启动器）均已打入 APK。

### 2026-12-25 — `assembleOtherRelease`（1.15.0-beta.6 / versionCode 765，审计修复重编）

- 命令：`cd clients/android && ./gradlew :app:assembleOtherRelease -Dorg.gradle.jvmargs="-Xmx3072m -XX:MaxMetaspaceSize=1024m" --max-workers=2`（BUILD SUCCESSFUL，5m01s；含 R8 `minifyOtherReleaseWithR8`、`lintVitalOtherRelease`、`packageOtherRelease`）。
- 产物目录：`clients/android/app/build/outputs/apk/other/release/`
  - `NaraBox-1.15.0-beta.6-arm64-v8a.apk` — 59,987,774 bytes，SHA-256 `2c0166e242358d515cc33ed8d4182b96804995413737265d3bc950fbcce67de5`
  - `NaraBox-1.15.0-beta.6-universal.apk` — 同内容（仅 arm64 ABI），SHA-256 同上
- 原生库：已随本次 Go 核心修复通过 `./clients/android/scripts/build_core.sh` 重新编译（`libbox.aar`、`libbox-legacy.aar`、`libboxcore.so`，NDK 30.0.16248370）。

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
