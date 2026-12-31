# Android 客户端定制说明（`clients/android`）

`clients/android` 是一个独立的 Git 子模块，远端为 `EsquireProud547/sing-box-for-android`（上游为 `SagerNet/sing-box-for-android`）。它与上游最大的区别是：**除了保留原版 VpnService 模式，还增加了通过 Root（`su`）运行 `narabox-root` 独立守护进程的模式，以及一整套 Profile 配置覆写流水线。**

在 Android 目录内执行 Git 命令时请注意：提交发生在子模块仓库，父仓只记录子模块 commit 指针（gitlink）。

## 1. 应用基本信息

- 应用名称：`NaraBox`（`settings.gradle.kts` 中 `rootProject.name = "NaraBox"`）。
- Application ID：`io.narabox.android`（注意与 Kotlin 包名 `io.nekohasekai.sfa` 不同）。
- 当前版本：见 `clients/android/version.properties`（`VERSION_NAME` 与上游核心版本对齐，例如 `1.15.0-beta.7`）。
- ABI 限制：**仅支持 `arm64-v8a`**（`abiFilters` 和 `splits.abi` 均已写死，与 `scripts/build_core.sh` 只产出 arm64 二进制/AAR 对应）。
- minSdk：默认 `24`；`otherLegacy` flavor 为 `23`（受 `quickjs-kt-android` 最低要求限制）。
- 构建工具链：JDK 21、NDK `28.0.13004108`、Gradle Wrapper `9.7.0`、AGP/Kotlin Compose/KSP，已启用 detekt 与 Spotless（ktlint）。

## 2. Flavor 与 Build Type

`app/build.gradle.kts` 定义了 `vendor` 维度下的三个 flavor：

| Flavor | minSdk | 源码目录叠加 | 说明 |
| --- | --- | --- | --- |
| `play` | 24 | `main` + `minApi24` | Google Play 渠道（无 `src/github` 源码，通常对应无自更新渠道包） |
| `other` | 24 | `main` + `minApi24` + `github` | 通用/自更新渠道包（日常使用最常用） |
| `otherLegacy` | 23 | `main` + `minApi21` + `github` | 低版本兼容渠道；使用 `libbox-legacy.aar`，`minSdk = 23`（注释说明 23 来自 QuickJS 覆写引擎要求，而非核心） |

构建变体示例：

- 编译代码：`./gradlew :app:compileOtherDebugKotlin`
- Debug 打包（无需 keystore）：`./gradlew :app:assembleOtherDebug`
- Release 打包：默认开启 R8/ProGuard，并使用名为 `release` 的签名配置。需要在 `local.properties`（或 base64 编码的环境变量 `LOCAL_PROPERTIES`）中提供：
  - `STORE_FILE`（可选，默认 `release.keystore`）
  - `KEYSTORE_PASS`
  - `ALIAS_NAME`
  - `ALIAS_PASS`

本地自测时若不配 keystore，`debug` 构建不会强制使用 release 签名，可直接安装调试。

Release 构建开启 R8（`isMinifyEnabled = true`）并强制使用 `release` 签名配置：

- `STORE_FILE` 相对于 `app/` 目录解析（本机现有 `app/narabox-temp.keystore`，`local.properties` 已指向它）；未配置时回退 `app/release.keystore`。
- 产物：`app/build/outputs/apk/other/release/NaraBox-<version>-arm64-v8a.apk`（Gradle 打包脚本去掉了 `-release` 后缀；`universal` 版本同内容，仅 arm64 ABI）；Debug 在 `.../other/debug/`（`NaraBox-<version>-arm64-v8a-debug.apk` 与 `universal-debug.apk`）。
- `local.properties` 与 keystore 均被 `.gitignore` 忽略，禁止提交。

## 3. Root TUN 启动链路

Android 侧核心控制类位于 `app/src/main/java/io/nekohasekai/sfa/bg/`：

- `RootDaemonController.kt`：负责 Root 守护进程的完整生命周期。
  - **启动与资源控压**：仅在检测到残留状态或存活进程时先跑清理，直接用 Java 文件权限 API 设配置 `0600`（省去多余 `su chmod`），通过 libsu 在 `su` 中启动 `narabox-root`；仅在用户显式开启 `Settings.oomKillerEnabled` 时透传 OOM 上限参数，否则由守护进程默认运行仅监控模式以激活 `sing-tun` `MemoryPressure` 动态缓冲缩容与闲置内存回收；Root TUN 原生 Go 栈下可选开启 `multi_queue`（多核并行 TUN I/O）；监听 `ACTION_DEVICE_IDLE_MODE_CHANGED` 通过 `CONFLATED` 串行通道以单次时间戳核验 shell 向守护进程发 `SIGUSR1`/`SIGUSR2` 实现 Android Doze 休眠暂停、堆内存归还与唤醒；`ServiceNotification` 仅在亮屏启动时拉起状态流并去重空闲网速更新以消除无意义 Binder IPC；连点设置触发的重载合并为单队列（1 在途 + 最多 1 待执行）；`SIGTERM` 优雅退出时跳过冗余的残留 shell 清理与 `chown -h -R`（异常/`SIGKILL` 退出仍执行完整残留清理）。
  - **控制面 socket 路径**：libbox 的 standalone 命令客户端默认拨 `<filesDir>/command.sock`，Root daemon 监听 `<filesDir>/root-tun/command.sock`。`RootDaemonController.applyCommandSocketPath`（加锁 + 去重状态机）在 daemon 运行/探测成功时调用 `libbox.SetCommandSocketPath` 切到 root socket，停止/确认无进程时恢复默认；`Application.setupLibbox()` 在 `setupAccess` 锁内 `setupCompleted = true` 之前按零 `su` 的 `LocalSocket` 连通性同步一次（不阻塞启动也不弹 Root 授权，消除冷启动并发拨错 socket 竞态）；daemon 存活但 socket 瞬时未就绪时不清 override。
  - **单实例、串行化与残留**：Go 侧 `<base-dir>/root-tun.lock` `flock` 独占（`O_NOFOLLOW` + 普通文件校验）；Kotlin 侧 `RootDaemonController` 通过 `operationMutex` + `launchGeneration` 串行化启停/探测与重载读写（在途重载停止先发无破坏性 `SIGTERM`，`reload()` 拨号前复核代际号与 `stopping` 防误拨新实例，`onDestroy` 后台线程携带代际号避免误杀新实例），`RootTunService` 与 `BoxService` 均维护 `serviceSessionSeq`、`startJob`、`lifecycleMutex` 与 `stopInProgress`，并在应用级 `ServiceTransitions.scope` 执行 `stopService()` 防止系统回调 `onDestroy()` 取消停服或并发启停抢占 `command.sock`/关闭新会话 fd，`ServiceTransitions` 以 `STOP_EVERYTHING_TIMEOUT_MS = 40_000L` 约束切换与停服并向调用方返回清理是否按时完成（先等 `RootTunService.awaitStopped()` 与 `BoxService.awaitStopped()` 再做兜底停服），`switchRunMode()` 在 12s Root 授权检查后再采样运行态并在触发重启前提前结束 `isSwitchingMode` 避免 VPN 重启被丢弃，`BoxService.start()` 同样守卫 `isSwitchingMode`；模式切换与开机脚本同步（`RootDaemonController.isSyncingBootScript` `StateFlow`）均在应用级执行并在设置页重入时自动回刷状态；全部 libsu root 脚本（`buildResidualCleanupScript`、`buildStopAndWaitScript`、`buildVerifiedSignalScript`、`syncBootScript`）均包入 POSIX 子 shell `( ... )` 彻底保活常驻 `su` Shell；`runResidualCleanupShell` 全程采用纯 POSIX `sh`（零 `awk` 依赖）并回传真实 `clean_rc` 退出码，通过 `ipt_exec`/`restore_apply` 自动兼容 Android 6–8 `-w 2` 回退，`clean_chain` 先探测 `-S` 跳过缺失链的 4 次冗余 fork，再先执行共享 `sing-tun` 清理（跳过 `sing-box-*` 链内规则仅删外部钩子跳转，失败以 heredoc 逐条删除并校验 `after_dump` 全部非零退出码）覆盖全部 8 条 `narabox-*` 链（含 `mangle/narabox-dns-mark`、IPv4 `mangle POSTROUTING narabox-dns-v4guard`、IPv6 `mangle POSTROUTING narabox-dns-v6guard` 与 `filter/narabox-v6-blk`）、`sing-box`/`sing-box-*` 钩子跳转及两阶段全量 flush/delete、`table 2022` 与自定义 `iproute2_table_index`、`iproute2_rule_index..+10` 非表策略规则（覆盖 `strict_route` `unreachable`/`goto`/`nop`）以及在删除 `sing-tun` `auto_redirect` `pref 1` 与 `32768` 规则前先清空其引用的自定义随机路由表，再经 `del_persisted_rule`（32 轮上限并识别 `EPERM`/`EACCES`/`EBUSY`）清理 rules 文件（含 `inet_mark`/`inet6_mark`/`inet_goto`/`inet6_goto`/`inet_nop`/`inet6_nop`）并在全部干净后才删 rules/`.tmp`；`root-tun.lock` 有意保留。`probeRunning()` 通过 `resolveTargetDaemon()` 识别存活进程，仅在发现崩溃残留时清理自有链并写入 `root-tun.shared-dirty` 标记（含自定义路由表号与 `rule:<idx>` 规则优先级）确保后续 `stopInternal()`/`ServiceTransitions` 仍补做共享 `sing-tun` 清理且仅在 `clean_rc == 0` 成功后清除该标记与 Go 侧 `root-tun-dns.dirty`。`RootTunService.onStartCommand` 每次启动复位 `stoppedIntentionally`、标记 `startedBySelf` 并始终满足前台通知契约（含 `Stopping` 窗口期），同时确保 DataStore 与 libbox 初始化完成（覆盖开机脚本冷启动）；`onBind()` 探活恢复纳入 `lifecycleMutex` 并在主线程原子切换状态后尽力通过 `startForegroundService` 提升为正式前台服务，防止 UI 解绑导致服务销毁并触发 30s 看门狗断网；仅绑定未启动的 `RootTunService` 在 `onDestroy()` 时不会误触后台 `su` 清理。`ServiceTransitions.awaitLibboxStopped` 探测前清除 root socket 覆盖并通过可取消的 `probeCommandServerAlive()`（取消/超时时调用 `client.disconnect()` 中断阻塞 JNI）探测默认 `<filesDir>/command.sock`。
  - **二进制来源**：打包在 `jniLibs/arm64-v8a/libboxcore.so`（由 `scripts/narabox_launcher.c` 编译出的 5.8 KB 轻量 C PIE 启动器），安装后与 `libbox.aar` 内的 `libbox.so` 并排位于 `nativeLibraryDir`；运行时通过 `dlopen` 加载同目录 `libbox.so` 并调用其导出的 `narabox_run_root` C 符号（`other`/`play` 渠道同时天然获得 `with_naive_outbound` 支持）。
  - **停止/保活**：除主动停止外，支持由 `bootScriptMutex` 串行化并原子写入 Magisk 开机脚本 `/data/adb/service.d/narabox_start.sh`（`BOOT_SCRIPT_PATH`，先写 `.tmp` 并 `chmod 755` 再 `mv -f`，含 `am start-foreground-service || am startservice` 兼容 API 23–25），用于重启后拉起（切回 VPN 模式时自动关闭并校验移除结果，移除失败则中止切模式，开关写入在 `ServiceTransitions.scope` 中执行防退出页面半写）；App 被强杀时由核心侧的 UID 看门狗兜底关闭。`stopInternal()` 先置 `stopping` 并恢复默认 socket 路径，通过单次 `su` 脚本（`buildStopAndWaitScript`，使用 POSIX `sh` 内建 `IFS= read -r` 读取 `/proc/<pid>/stat` 避免轮询期反复 fork `cat`，并兼容不支持小数 `sleep 0.1` 的旧版 toybox 按 `1s` = `10` 步推进）在 `SIGTERM`（等最多 9 秒）与 `SIGKILL`（等最多 3 秒）前均核验 `startTimeTicks` 防止 PID 复用误杀并消除轮询期百次 shell 往返，同时支持刚启动阶段 `ticks == 0` 取消时的 `fallbackPid` 兜底终止；仅在实际存在运行进程或磁盘残留（含 `root-tun.shared-dirty`）且未确认 `EXITED_CLEAN` 时运行残留脚本与 `chown`（编译失败等未启动场景不误清全局规则），清理文件放 `finally`；`RootTunService.onDestroy` 仅在 `startedBySelf && !stoppedIntentionally` 时在独立线程里携 `expectedGeneration` 最多等 15 秒停服，避免主线程 ANR、模式切换误清理或滞后线程误杀新实例。
  - **零落盘配置投递与重载**：优先通过命名管道 FIFO（`FifoDelivery`：`Os.open(..., O_WRONLY, 0)` + `S_ISFIFO` 校验，启动期 `--config-file` / 重载期 `--reload-fifo`）向守护进程交付紧凑编译 JSON，读取后立即 unlink 避免节点凭据落盘（仅在 FIFO 不可用时降级 `--fallback-config-file` 且核心读后即删），同时以 `>> root-stderr.log 2>&1`（`O_APPEND`）配合 Go 侧 2 MiB 有界截断控制日志体积。重载时通过可取消的 `callCancellableReload()` 调 Go 侧 `ManagedService.ReloadService`（Go 服务端自带 40 秒超时与自动回滚，Kotlin 侧 45 秒外层超时/取消会调用 `client.disconnect()` 中断阻塞 JNI；停止态下不弹误报重载告警）。
- `VPNService.kt`：普通 Android VpnService 模式，继续使用 `libbox.aar`。本 fork 有一条重要原则：**保证上游 VPN 和 NORMAL 模式的行为不被 Root TUN 改动污染**（2026-12-23 已加固并落实到代码）：
  - `BoxService` 的 `overrideOptions()` 恢复上游原生实现，`Settings.autoRedirect` 和按应用包列表统一交给 libbox Go 侧 `daemon/instance.go` 应用（`AutoRedirect && AutoRoute`、包列表 append 语义完全一致）。若列表中残留 Root 多用户 `pkg#userId` 格式，会先去掉 `#` 后缀防止 VpnService API 抛异常。
  - **默认零改动直通**：当原始配置可被 libbox 原生解析、本身已含 `tun` 入站（`NORMAL` 模式下不含 `tun`）且不含已移除的旧版 `stack: "gvisor"`/`"mixed"`，且没有启用的自定义覆写、也没有显式修改网络调参项（或开启了 `disableAllOverrides`）时，`compileForVpnOrNormal` 直接返回原始配置字节给 libbox，不做 JSON 往返、不剥离用户 TUN 字段；若原始配置为 YAML 或含旧版 TUN 字段导致 `hasTunInbound` 解析失败，则强制进入 `ConfigCompiler` 编译标准化；NORMAL 模式下若用户显式开启了 DNS/Route/Dialer 网络调参，也会正常应用而不注入 TUN 入站。
  - **显式“VPN Service”模式保证生效**：`detectServiceMode()` 按 `Settings.runMode` 显式选择（VPN / NORMAL / ROOT_TUN）返回服务类型，绝不把用户选的 VPN 静默降级成 NORMAL `ProxyService`。若用户选 VPN Service 而配置（或覆写后的编译结果）缺少 `tun` 入站，会自动在编译阶段注入标准默认 TUN（`auto_route: true`、双栈地址）再交给 libbox，确保 VpnService 真正建立系统隧道；`auto_redirect` 与按应用代理仍由原生 `overrideOptions()` 处理。
  - 即使用户启用了自定义覆写或调参，VPN 模式下 `RuntimeTunInjector` 也只处理覆写与显式调参，绝不删 `include_uid`/`exclude_interface` 等字段，且 `auto_redirect` 与包列表不重复注入；路由前缀清洗按字段区分，保留 `route_address` 的 `0.0.0.0/0`、`0.0.0.0/1`、`::/0`、`::/1` 与 `route_exclude_address` 的 `0.0.0.0/8`。
  - **网络回调去重与通知同步**：`DefaultNetworkMonitor`（上游分叉点）修复 `interfaceName == null` 忙等自旋并缓存 `(lastNetwork, lastInterfaceName, lastInterfaceIndex)`，避免 `onCapabilitiesChanged` 高频触发时重复执行 `NetworkInterface.getByName()` 与 JNI `updateDefaultInterface()`；`ServiceNotification` 在 `notificationBuilderLock` 内同步 `ACTION_SCREEN_ON`/`ACTION_SCREEN_OFF` 的 `connect()`/`disconnect()`。
  - 订阅更新默认（`useProxy=false`）走上游 libbox 原生 HTTP 客户端（modernTLS、HTTP/2、Go 重定向，不暴露响应头，因此不会刷新订阅流量/到期信息）；只有用户显式打开“通过代理更新”开关时才使用本地 HTTP 代理连接（优先复用 VPN 模式运行时开启的 `VPNService.activeHttpProxy` / `BoxService.activeVpnLocalHttpProxy`、`NORMAL` 模式下 `BoxService.activeNormalHttpProxy` 或 `ROOT_TUN` 模式下按需自动注入的本地回环 `127.0.0.1` `mixed` 入站，支持有界 `gzip`/`deflate` 解压与损坏流 `Accept-Encoding: identity` 回退重试，读取 `subscription-userinfo` 并自动识别 `expire ≈ Date ±30s` 的按量订阅）；全部订阅更新统一经 `SubscriptionUpdateCoordinator`（按配置 ID 加锁防并发、升序批量锁防死锁、`ProfileFetchIdentity` 乐观核对防覆盖编辑/删除、HTML 错误页拦截、内容未变跳过写盘重载与合并去抖重载）执行；远程订阅更新校验在 `checkConfig()` 直检失败时自动经 `RuntimeConfigHelper.validateRemoteProfileContent()` 回退编译校验以兼容 YAML/JSONC/旧版 `stack` 与覆写；远程覆写支持持久化“通过代理更新”与“每小时自动更新”（接入 `UpdateProfileWork` 定时调度），且在 `ROOT_TUN` / `NORMAL` 运行态下直连刷新失败时自动回退本地代理重试。
  - **隐私、本地迁移、低功耗渲染与诊断能力**：`DiagnosticRedaction` 对错误弹窗、Logcat、`RootDaemonController`/`RootTunService` 失败输出与 `DebugInfoExporter` 导出日志做 URL/凭据/私钥/私有路径自动脱敏；`StreamingRootProcess` 以独立 libsu shell + 首行 `$$` 标记实现可取消流式 Root 进程终止（避免与主 shell 队列死锁）；`RootFailureDeduplicator` 按会话与脱敏指纹去重 Root 失败告警；应用设置支持“隐藏后台卡片”（`Settings.excludeFromRecents` + `AppTask.setExcludeFromRecents()`）与 **本地备份与恢复**（`LocalBackupManager.kt`，ZIP 打包导出全部配置、覆写脚本与服务/网络设置，支持“合并导入”与“完全替换”两种模式，拒绝重复 ZIP entry 并对越界 `scopeProfileIndex` 安全降级为禁用，替换恢复后自动触发 `MainActivity.reconnect()` 对齐服务绑定）；仪表盘将 1 Hz 实时指标（内存/协程、连接数、收发网速）隔离至 3 个 `@Immutable` 独立 `StateFlow`（零根级重组，空载精准 1.0 fps），`LineChart` 复用 `Path`/`DashPathEffect`，并新增可排序/可关闭的“当前路由与出口”卡片（`CardGroup.RouteExit`：防环路由面包屑 + 观察出口 IP/ASN 与隐私掩码，支持 `ROOT_TUN`/`NORMAL` 走本地代理探测并显式发送 `Connection: close` 杜绝 `CLOSE-WAIT`）；工具页新增“网络诊断”（`tools/diagnostics`：路由路径横幅、出口 IP/ASN、DNS 与 FakeIP 识别、常用服务并行连通性探测与一键打开 GMS `GcmDiagnostics`）。
  - **上游对齐的 Material 3 设置界面**：`ServiceSettingsScreen`、`NetworkTuningScreen`、`AppSettingsScreen`、`OverrideListScreen` 与 `DiagnosticsScreen` 统一遵循上游 SFA 的 `surfaceContainer` 卡片、`labelLarge` 分区标题、`Icons.Outlined.*` 主色图标、`bodyLarge`/`bodyMedium` 字阶、`0.38f` 禁用态透明度、12dp 首尾圆角裁剪水波纹与 `selectableGroup()` 单选弹窗；服务设置清晰拆分为「运行模式」「TUN 与防护」「Root TUN」「日志与调优」（跨全模式可用）与可折叠的「高级 TUN 参数」（显示已自定义项计数），中英文文案术语严格同步。

## 4. 配置覆写流水线（`sfa/override/`）

包路径：`clients/android/app/src/main/java/io/nekohasekai/sfa/override/`。用户配置的转换不是零散正则替换，而是固定顺序的处理链：

| 文件 | 职责 |
| --- | --- |
| `JsOverrideEngine.kt` | 使用 QuickJS 执行用户自定义 JavaScript 覆写脚本；已启用**原生求值超时**（commit `56125c4`），防止死循环脚本卡死 App |
| `YamlJsonCodec.kt` | YAML 与 JSON 互转，用于覆写片段或规则集格式转换 |
| `DeclarativePatcher.kt` | 声明式补丁：按声明式配置对 JSON 节点做增删改，替代易碎的字符串替换 |
| `ProfileMerger.kt` | 合并配置片段（如多个覆写片段、订阅配置与追加片段合并） |
| `RuntimeTunInjector.kt` | **运行时 TUN 注入器**：即使关闭了其他覆写选项，只要走 Root TUN 模式，也会保证注入必要的 TUN inbound 与路由参数；VPN / Root TUN 支持有序自定义 `address`、`dns_mode`/`dns_address`、`route_address`/`route_exclude_address`（纯 Kotlin 严格数字 IP/CIDR 校验，杜绝主线程 DNS 解析）与预匹配端口绕过（在 `sniff` 前注入 `action: "bypass"` 规则）；开启 `bypassPrivateNetwork` 时，`ROOT_TUN + auto_redirect` 改为在最后一条 `sniff`/`hijack-dns`/`protocol: dns` 规则之后注入带纯 `direct` `outbound` 的规则级 `ip_is_private`（尊重 `invert: true`），VPN 与非 `auto_redirect` 模式自动跳过与 `fakeip` 网段（如旧版 `fc00::/18`）或外部 `dns_address` 重叠的私有 CIDR 并回退规则级 `ip_is_private -> direct`；关闭 TUN IPv6（`ipv6Enabled = false`）时同步剥离同时配有 `inet4_range` 的 `fakeip` 服务器的 `inet6_range` 与 `loopback_address` 中的 IPv6 项；Root TUN 支持自定义 `interface_name`、UID 0 策略（`include`/`default`/`exclude`，自动归并 UID 区间、将 `0:N` 拆解为 `1:N` 并在 `include` 时保障 `include_android_user` 包含用户 0）、网卡包含/排除与显式「仅本机（`lo`）」筛选（含热点/USB/Wi-Fi 角色标注）、`auto_redirect` 下的下游 MAC 筛选（`include_mac_address`/`exclude_mac_address`，支持邻居 MAC 自动发现）与自定义 `loopback_address`，以及 `route_address_set`/`route_exclude_address_set`；`NORMAL`（仅代理）模式自动剥离 `tun` 入站并在纯 TUN 配置上回退注入本地 `mixed`（`127.0.0.1:2080`）；全模式支持 `log.level`/`log.disabled` 与 DNS 进阶调优（`reverse_mapping`、`client_subnet`、`disable_cache`、`cache_file.store_fakeip`） |
| `RuntimeConfigHelper.kt` | 统一构造 `RuntimeTunParams`、发现本机网卡与当前配置 `rule_set` 候选列表，以及编译并校验只读生效配置预览 |
| `ConfigCompiler.kt` | 上述步骤的总编排/编译入口，产出最终可执行 JSON（运行时传 `prettyPrint = false` 输出紧凑 JSON，调试与生效配置预览保持格式化输出） |

对应 UI 页面位于 `compose/screen/settings/ProfileOverrideScreen.kt`。`OverrideManager` 通过 `mutationMutex` 串行化全部增删改排并在写盘前确认记录仍存在，删除 Profile 时由 `ProfileManager.delete()` 级联清理所属局部覆写与磁盘文件；覆写失败时要求回滚，不允许把 App 置于“半生效”的坏配置状态（对应单测：`DeclarativePatcherTest`、`ProfileMergerTest`、`RuntimeTunInjectorTest` 等）。

## 5. 开发与测试命令

在 `clients/android` 目录下执行：

```bash
# 单元测试（override 和 RootPackageResolver 的单测都在这里跑）
./gradlew :app:testOtherDebugUnitTest

# Kotlin 编译检查
./gradlew :app:compileOtherDebugKotlin

# 格式化检查（Spotless = ktlint；提交前先 spotlessApply 再 spotlessCheck）
./gradlew :app:spotlessApply spotlessCheck

# Debug / Release 打包
./gradlew :app:assembleOtherDebug
./gradlew :app:assembleOtherRelease    # 需要 local.properties 配好 keystore

# 修改核心 Go 代码后，重编三个原生库（回到仓库根目录执行更方便）
cd ../.. && ./clients/android/scripts/build_core.sh
```

> `detekt` 说明：fork 未维护 `baseline.xml`，`./gradlew detekt` 在干净 HEAD 上即报约 2500+ 条历史存量问题（当前基线 2528 条，含大量上游文件与历史 Kotlin 代码），不作为门禁；请以 `spotlessCheck` + Kotlin 编译 + 单元测试作为门禁，若运行 detekt 仅作增量参考并如实报告。
>
> 本机内存约 6.6GB，Release 的 R8 阶段较重，建议加 `-Dorg.gradle.jvmargs="-Xmx3072m -XX:MaxMetaspaceSize=1024m" --max-workers=2` 串行打包。

代码风格以 `.editorconfig` 为准：4 空格缩进、单行上限 140 字符、允许尾随逗号、禁用部分 ktlint 严格命名限制（为 Compose 函数放行）。

## 6. 提交纪律（子模块两层提交）

Android 改动必须按下面顺序提交，顺序错了父仓会指向不存在的子模块 commit：

1. 在 `clients/android` 内完成 `git add` 和 `git commit`（必要时 `git push origin <branch>`）。
2. 回到主仓库根目录，确认 `git diff clients/android` 只显示预期的子模块指针变化，再提交一个 `chore(android): update clients/android submodule ...`（或对应 `fix`/`feat`）的 commit。
