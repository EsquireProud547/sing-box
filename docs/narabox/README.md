# NaraBox Fork 总览与快速构建

## 1. 这是什么

本仓库（`origin` = `https://github.com/EsquireProud547/sing-box.git`，`upstream` = `https://github.com/SagerNet/sing-box.git`）是上游 sing-box 的 fork，服务于 **NaraBox** Android 客户端（applicationId：`io.narabox.android`）。

当前上游基线为 **`v1.15.0-beta.8`**，开发分支为 `feat/1.15.0-beta.8`。相对上游，本 fork 的核心增量很小且刻意保持克制：

- 新增隐藏子命令 **`sing-box narabox-root`**（仅 `linux` build tag）：在 Android Root（`su`）环境下作为独立 TUN 守护进程运行，复用上游 `daemon.StartedService` 的 gRPC 控制面，并接管 DNS 劫持、IPv6 防泄漏与 FIFO 零落盘配置投递。核心实现位于共享包 `experimental/naraboxroot/`（`cmd/sing-box/cmd_narabox_root.go` 为薄 cobra 入口），同时通过 `experimental/libbox/narabox_root_android.go` 在 `libbox.so` 中导出 C 入口 `narabox_run_root`，由 5.8 KB 轻量 C 启动器（`clients/android/scripts/narabox_launcher.c` 编译为 `libboxcore.so`）`dlopen` 调用，避免在 APK 中打包两份完整 Go 核心。
- 调整 `experimental/libbox/ffi.json`：保持 `build.tags` 与上游 `v1.15.0-beta.8` 完全一致（不再额外加入 `with_gvisor`），仅将 NDK 版本提取为 `${NDK_VERSION}` 变量供脚本注入。
- 补充独立 libbox 扩展文件 `experimental/libbox/memory_narabox_*.go`（Bionic 原生堆页回收 `purgeMemory`）与 `experimental/libbox/narabox_helpers.go`（无断连 DNS 刷新 `CommandServer.ResetDNS()`），以及最小补丁 `command_socket_override.go` + `command_socket_unix.go`（`SetCommandSocketPath` 供 Root TUN 切换到 `<filesDir>/root-tun/command.sock`，默认空值完全保持上游行为）。
- 将 `clients/android` 子模块指向个人 fork `EsquireProud547/sing-box-for-android`，承载 Root TUN 生命周期、配置覆写流水线、网络诊断与本地备份迁移。

**上游功能零触碰承诺**：
- Go 侧 `option/`、`route/`、`daemon/`、`protocol/` 与 `.github/` 目录与上游 `v1.15.0-beta.8` **完全一致（0 字节差异）**，`FindProcess` 保持上游 `bool` 类型。Root TUN 的进程查找由 `narabox-root` 不注册 `PlatformInterface` 天然隔离。
- Android 侧 VPN / NORMAL 模式在无自定义覆写、无显式调参时**原样透传配置字节**，`auto_redirect` 与按应用代理由 libbox 原生 `OverrideOptions` 处理（与上游 `daemon/instance.go` 一致）；默认订阅更新也使用上游 libbox HTTP 客户端。

> 除上述内容外的全部协议、路由、DNS、TUN、TProxy 能力均来自上游。开发时严禁把这些定制扩散到普通 VPN / libbox 模式中。

## 2. 仓库与子模块结构

| 路径 | 说明 | 是否初始化 |
| --- | --- | --- |
| `cmd/sing-box/cmd_narabox_root.go` | `narabox-root` 薄 cobra 入口（委托 `experimental/naraboxroot.Run`） | 主仓代码（仅 `linux` tag） |
| `experimental/naraboxroot/` | `narabox-root` 共享核心实现：`run.go`（生命周期/锁/信号/FIFO/参数）、`service.go`（gRPC handler 与回滚）、`dns_config.go`（DNS 配置纯函数）、`dns_hijack.go`（10 链 iptables/netlink 安装清理，含 `narabox-mss-*` 核心自身 TCP MSS 钳制）、`sys.go`（看门狗、2 MiB 日志截断与 `chownRecursive`）、`memory_android.go`/`memory_other.go`（Bionic 内存回收）、`cgo_export_android.go`（`libbox.so` C 导出入口 `narabox_run_root`）及配套单元/加固测试 | 主仓代码（仅 `linux` / `android && cgo` tag） |
| `experimental/libbox/ffi.json`、`narabox_root_android.go`、`memory_narabox_*.go`、`narabox_helpers.go`、`command_socket_override.go`、`command_socket_unix.go`、`command_socket_override_test.go` | libbox 构建配置、`narabox_run_root` 符号引入、原生内存回收、`ResetDNS()` 与最小拨号路径补丁（`SetCommandSocketPath`） | 主仓代码（仅 `command_socket_unix.go` 与 `ffi.json` 触碰上游文件） |
| `clients/android` | NaraBox Android 客户端（Git 子模块，独立仓库与提交历史） | 已初始化（fork 分支 `feat/1.15.0-beta.8`） |
| `clients/apple`、`clients/desktop`、`clients/windows` | 上游客户端子模块 | **空目录（未初始化）**，日常开发无需拉取 |

克隆/更新建议：

```bash
# 只拉取 Android 子模块，不要无脑 git submodule update --init --recursive
git submodule update --init clients/android
```

## 3. 构建环境要求

- **Go**：`go.mod` 声明 `go 1.26.11`（本机已验证 `go1.27.5` 可用）。注意项目依赖大量 `go:linkname` 与 `-checklinkname=0`，**不要随意指定自动升级 toolchain 去编正式发布包**；Makefile 默认 `GOTOOLCHAIN=local`。
- **Android 构建**：JDK 21、Android SDK（compileSdk 37）、NDK **`28.0.13004108`**（`app/build.gradle.kts` 与文档默认使用该版本；`build_core.sh` 未找到 28 时会自动选用本机 `ndk/` 下最新版本，本轮本机验证实际使用 `30.0.16248370`）。
- **系统依赖**：运行 `narabox-root` 的环境（Android Root shell 或 Linux 测试机）需要 `ip`（iproute2）、`iptables`/`ip6tables`、`ndc`（Android DNS 缓存刷新，非 Android 平台自动跳过）。

## 4. 常用构建命令

### 4.1 编译桌面 / Linux CLI（开发自测）

在仓库根目录执行：

```bash
# 无额外 tag 的基础编译（必须能通过）
go build ./cmd/sing-box

# 带默认完整标签编译（与 CI 一致）
go build -tags "$(cat release/DEFAULT_BUILD_TAGS_OTHERS)" \
  -ldflags "$(cat release/LDFLAGS)" \
  -o sing-box ./cmd/sing-box

# 交叉编译 Android arm64 版 sing-box 二进制（可选 CLI 校验，无 with_gvisor，与上游 1.15 一致）
CGO_ENABLED=0 GOOS=android GOARCH=arm64 go build \
  -tags "with_quic,with_wireguard,with_utls,with_clash_api,with_openvpn,with_openconnect,with_ikev2,with_sstp,with_usbip,with_tailscale,badlinkname,tfogo_checklinkname0" \
  -ldflags "$(cat release/LDFLAGS)" \
  -o /tmp/libboxcore ./cmd/sing-box
```

> 提示：日常直接编 Android 包请使用下面的一键脚本 `scripts/build_core.sh`，它里面写死了与 AAR 匹配的完整 tag 和 `ldflags`，不容易漏。

### 4.2 一键构建 Android 原生核心（推荐）

脚本位置：`clients/android/scripts/build_core.sh`（从 Android 子模块内或根目录调用均可，脚本会自动定位仓库根目录）。

它会生成三份产物（**全部只编 `arm64-v8a`**）：

1. `clients/android/app/libs/libbox.aar`：普通非 Root VPN Service 与 Root TUN 共享的 sing-box 核心（导出 `narabox_run_root` C 符号）。
2. `clients/android/app/libs/libbox-legacy.aar`：`otherLegacy` flavor 使用（`minSdk 23` 兼容线，同样导出 `narabox_run_root`）。
3. `clients/android/app/src/main/jniLibs/arm64-v8a/libboxcore.so`：**由 `scripts/narabox_launcher.c` 编译出的 5.8 KB 轻量 C PIE 启动器**，通过 `dlopen` 加载同目录的 `libbox.so` 并调用 `narabox_run_root`，省去重复打包 ~63 MB Go 核心二进制。

```bash
cd /path/to/sing-box
./clients/android/scripts/build_core.sh

# 可通过环境变量覆盖版本号和 NDK
VERSION=1.15.0-beta.8 NDK_VERSION=28.0.13004108 ./clients/android/scripts/build_core.sh
```

### 4.3 构建 Android APK

先进入子模块目录，并确认 `local.properties` 中的 `sdk.dir` 指向本机 Android SDK：

```bash
cd clients/android

# Debug 包（不配置 keystore 也能直接打）
./gradlew :app:assembleOtherDebug

# Release 包（需要 local.properties 中配置 STORE_FILE / KEYSTORE_PASS / ALIAS_NAME / ALIAS_PASS；
# STORE_FILE/缺省 release.keystore 相对 app/ 目录解析，本机现有 app/narabox-temp.keystore）
./gradlew :app:assembleOtherRelease
```

APK 输出在 `clients/android/app/build/outputs/apk/other/release/`，文件名形如 `NaraBox-1.15.0-beta.8-arm64-v8a.apk`（Gradle 的 `fileName.replace("-release", "")` 会去掉 `-release` 后缀；`arm64-v8a` 与 `universal` 仅含 arm64 ABI，内容一致）。（release 使用 R8 `isMinifyEnabled=true` + release 签名；debug 输出在 `.../other/debug/`，文件名保留 `-debug` 后缀。）三个 flavor 的区别见 [android.md](android.md)。

> 本机内存提示：当前开发机内存约 6.6GB，而默认 `gradle.properties` 堆配置偏大，若一次并行构建多个 release 变体（R8 压缩阶段）容易 OOM 杀掉 Gradle daemon。遇到 OOM 时加上低内存参数串行跑：
> ```bash
> ./gradlew :app:assembleOtherRelease :app:assemblePlayRelease -Dorg.gradle.jvmargs="-Xmx3072m -XX:MaxMetaspaceSize=1024m" --max-workers=2
> ```

## 5. 本地验证与测试

由于 **fork 当前阶段不做 CI 更改**（上游 workflow 不会在本仓库的 `feat/*` 分支 push 时触发），所有改动都依赖本地验证：

```bash
# 1. 定制代码格式/vet/竞态单元测试（在仓库根目录）
gofmt -l cmd/sing-box experimental/naraboxroot experimental/libbox/command_socket_*.go experimental/libbox/narabox_root_android.go experimental/libbox/memory_narabox_*.go experimental/libbox/narabox_helpers.go
go vet ./cmd/sing-box/ ./experimental/naraboxroot/
go test -race ./experimental/naraboxroot/ ./cmd/sing-box/

# 1.1 libbox 拨号路径补丁单测（该包含上游 linkname，需带 -checklinkname=0）
go test -ldflags "-checklinkname=0" ./experimental/libbox/

# 2. Android 定制代码编译、单元测试与格式检查（在 clients/android 目录）
cd clients/android
./gradlew :app:compileOtherDebugKotlin :app:testOtherDebugUnitTest :app:spotlessCheck

# 2.1 Debug / Release 打包（Release 需要 keystore 配置）
./gradlew :app:assembleOtherDebug
./gradlew :app:assembleOtherRelease
```

> `detekt` 说明：仓库未配置 `baseline.xml`，`detekt` 在干净 HEAD 上就会报约 2500+ 条历史存量告警（当前实测 2528 条，涉及大量上游未改文件），不作为合并门禁；门禁为 `spotlessCheck` + Kotlin 编译 + 单元测试。详见 [AI_AGENT_GUIDE.md](AI_AGENT_GUIDE.md) 第 6.2 节。

## 6. 进一步阅读

- [root-tun.md](root-tun.md)：`narabox-root` 运行参数、gRPC/SIGHUP 重载、DNS 劫持与 iptables 清理机制。
- [android.md](android.md)：Root/VPN/NORMAL 三种服务模式、配置覆写流水线、flavor 与签名说明。
- [CHANGELOG.md](CHANGELOG.md)：fork 修复/加固记录、验证结果与已知基线。
- [AI_AGENT_GUIDE.md](AI_AGENT_GUIDE.md)：**写给 AI 编码助手的严格开发规范（含“暂不做 CI 更改”红线）**，人类开发者同样建议遵守。
