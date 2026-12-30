# MiCloud2OneDrive (`m2od`)

[![CI](https://github.com/MagicalLiHua/MiCloud2OneDrive/actions/workflows/ci.yml/badge.svg)](https://github.com/MagicalLiHua/MiCloud2OneDrive/actions/workflows/ci.yml)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)
[![Platform](https://img.shields.io/badge/Android-arm64%20%7C%20API%2029%2B-green.svg)](docs/HYPEROS_PROFILES.md)

[English](README_EN.md) | 简体中文

将小米云服务（相册、笔记/待办、录音机、空间概览、应用备份等）无缝切换至 **OneDrive** 或 **WebDAV** 的开源一体化方案。

**一个 APK** 内置 Miuix 风格控制中心、LSPosed 轻适配层与纯 Go 编译的 `arm64` 核心服务（`m2od-core`）：无需 Termux，无需旧版第三方备份 App，**不内置任何 Client ID、密钥、Token 或代理节点**。

---

## 重要说明与安全边界

- **永久排除（严禁勾选 / 挂钩 / 代理 / 调度）**：
  - `com.miui.passwords`（小米密码）
  - `com.xiaomi.finddevice`（查找设备）
  - `com.xiaomi.account`（小米账号）
  - 小米私密相册加密文件（`serverId=1000`、`attributes & 16`、`secretKey`、`encryptInfo`、`.lsa` / `.lsav`）保持 fail-closed 仅留本地。
- **Alpha 阶段提醒**：切换前请保留一份独立备份，并先用少量测试文件验证上传与恢复。
- **编辑同步说明**：`相册编辑同步（OwnerEdits）` 默认关闭，开启后仅同步重命名、移动、复制、建/改相册等**云端账本元数据**，不会物理删除 OneDrive 上的原始文件。
- **代理作用域说明**：可选的独立 `mihomo` 代理关闭了 TUN、仅监听 `127.0.0.1:17890`，只加速 `m2od-core` 自身流量（含小米相册经核心读取的云端图片/视频/缩略图），不接管微软官方 OneDrive App 或系统浏览器。

---

## 核心功能

- **单包一体化与控制中心 UI**：首页提供核心启停、`[ 直连 | DoH 加速 | 独立代理 ]` 一键切换、云端空间进度条、快捷操作磁贴与自愈横幅；设置页提供内联开关（核心、独立代理、`OwnerEdits`、前台自动刷新）、免电脑「刷新相册同步开关」以及分块/并发/缓存调优芯片。
- **零硬编码凭据 + 双存储后端**：
  - **OneDrive**（`global` / `21vianet`）：首选 **Microsoft Device Code 设备码登录**（免回调 URL），同时支持 Azure PKCE 与个人 `rclone` 导入；凭据仅以 `0600` 保存在 `/data/adb/m2od/oauth.json`。
  - **WebDAV**：纯 Go 标准库实现（兼容 Alist、Nextcloud、群晖 NAS、坚果云等），支持路径囚禁、流式上传与禁重定向泄露认证头。
- **官方语义去重与低内存账本**：按小米相册原生协议实现 SHA-1 内容去重（`O(1)` 索引 + `StatByID` TTL 缓存）；`WriteDelta` 增量快路径配合 `GOGC=50` + `GOMEMLIMIT=256MiB` 与 `2 MiB` 日志轮转，大文件上传支持异步读回校验以跨过相册超时限制。
- **双模式网络加速**：
  - **免代理直连**：内置阿里/腾讯 DoH 预设、节点 TLS 优选（保留完整 SNI 与证书校验）、大文件多 TCP HTTP/1.1 并行 `Range` 下载、本地 `0600` 有界 LRU 媒体缓存（默认 `200 MiB`，可调或清空）。
  - **独立无 TUN `mihomo` 代理（可选）**：支持在 App 内一键从 ClashMeta / FlClash / 本地 YAML 盲提取并自动优化，仅放行微软/OneDrive 域名（含缩略图 CDN `svc.ms`、`spo-msedge.net`），通过 `routing-mark: 0x20000` 内核级绕开系统 VPN，不占 `VpnService` 槽位。

---

## 环境与配置要求

### 1. 手机端要求

| 项目 | 要求 |
| --- | --- |
| 架构 | 仅支持 `arm64-v8a` |
| 系统 | Android 10+（API 29+，`targetSdkVersion 35`），当前适配主线为 Xiaomi HyperOS |
| Root 环境 | Magisk / KernelSU / APatch（需支持 `/data/adb/service.d/` 开机脚本） |
| Hook 框架 | Zygisk + LSPosed（Xposed API 82+） |

### 2. 当前已适配的系统应用版本

适配层按**应用精确方法签名**匹配（非仅看系统版本）；未匹配到的版本会安全触发 `PROFILE_MISMATCH` 并保持零 Hook，可参考 [docs/HYPEROS_PROFILES.md](docs/HYPEROS_PROFILES.md) 提交适配。

| 应用 | 包名 | 参考已验证版本 | Profile ID |
| --- | --- | --- | --- |
| 小米相册 | `com.miui.gallery` | `4.3.1.18` | `houji-gallery-4.3.1.18-v1` |
| 小米便签 | `com.miui.notes` | `2.4.0.9` | `houji-notes-2.4.0.9-v1` |
| 小米录音机 | `com.android.soundrecorder` | `7.8.9.3` | `houji-recorder-7.8.9.3-v1` |
| 小米云备份 | `com.miui.cloudbackup` | `1.12.1.6.62.6` | `houji-cb-1.12.1.6.62.6-v2` |
| 小米云同步 | `com.miui.micloudsync` | `1.12.0.2.10` | `houji-micloudsync-1.12.0.2.10-v1` |
| 小米云服务 | `com.miui.cloudservice` | `1.12.0.10.50` | `houji-cloudservice-1.12.0.10.50-v1` |
| 常用语 | `com.miui.phrase` | `5.7.8` | `houji-phrase-5.7.8-v1` |

> 上述 7 个包名即默认 LSPosed 推荐作用域；请**切勿**额外勾选 `com.miui.passwords`、`com.xiaomi.finddevice` 或 `com.xiaomi.account`。

### 3. 云端存储账号（三选一）

- **OneDrive — 自建 Azure 应用注册（推荐）**
  1. 在 Microsoft Entra / Azure Portal 注册应用，受众类型选择与你账号匹配的类型（个人账号选个人 Microsoft 账户 / `consumers`）。
  2. 在「身份验证」中开启 **允许公共客户端流（Public client flows）**（设备码登录必需）。
  3. 在「API 权限」中添加委派权限：**`Files.ReadWrite.All`** 和 **`offline_access`**。
  4. 记录 **Application (client) ID**（**无需创建 Client Secret**）。
  5. 区域选择按**账号归属**而非物理位置：国际版选 `global`，世纪互联选 `21vianet`。
- **OneDrive — 个人 `rclone` 授权导入**
  - 准备**签发该 Token 的同一个 Client ID**、对应 tenant，以及 `rclone authorize "onedrive"` 输出的 token JSON 或单个 `[remote]` 段落（不要粘贴整份 `rclone.conf`）。
- **WebDAV 服务器**
  - 服务地址（推荐 HTTPS）、用户名、密码/应用密码与根路径；适用于 Alist、Nextcloud、群晖 NAS、坚果云等。

### 4. 可选：独立无 TUN 代理（国内大文件 OneDrive 用户推荐）

- 从官方渠道获取 `mihomo`（`linux-arm64`）二进制，放到 `/data/adb/m2od/proxy/mihomo` 并赋予可执行权限（`chmod 0755`）。
- 准备你自己的 Clash 兼容 YAML（本地文件，或手机上已安装 ClashMetaForAndroid / FlClash）。
- 详见 [docs/PROXY_SETUP.md](docs/PROXY_SETUP.md)。

---

## 快速开始

1. **安装完整 APK**：确保安装包内包含 `lib/arm64-v8a/libm2od_core.so`（自行构建见下文）。
2. **配置 LSPosed 作用域**：启用模块，**仅勾选**上方 7 个受支持应用（确认 3 个排除项未勾选），先不要急着打开大批量写入。
3. **部署并启动核心**：打开 App → **「设置」** → 拨开 **「核心服务」**（需 Root 授权），自动部署至 `/data/adb/m2od/` 并写入 `/data/adb/service.d/m2od-core.sh` 自启。确认顶部健康条变为绿色 `运行中`。
4. **连接云盘**：点击 **「云端存储账号」**，推荐选择 **OneDrive 设备码登录**（按提示打开链接输入设备码），或切换 **WebDAV** 填入服务器信息。
5. **选择网络通道**：
   - 在首页 `[ 直连 | DoH 加速 | 独立代理 ]` 一键切换。
   - **免代理用户**：切到 `DoH 加速` 后点「一键测速」优选节点。
   - **代理用户**：放置 `mihomo` 后，在设置页点 **「从其他代理软件导入」**，完成盲提取、过滤、选路与 `0x20000` 防套娃配置，再切到 `独立代理`。
6. **同步相册开关（免电脑）**：在设置页点击 **「刷新相册同步开关」**（通过 Android 原生只读 `SQLiteDatabase` 提取已开启自动备份的普通相册，自动跳过私密相册，无需电脑或 `sqlite3`）。如需同步相册内重命名/移动/建相册，再按需开启 **「相册编辑同步（OwnerEdits）」**。
7. **验证与重启**：点击首页「一键测速」确认链路通畅；重启手机后确认核心与代理自启正常，再用少量非重要文件完成一次上传与恢复校验。

---

## 常见问题与排错速查

完整排错步骤见 [docs/TROUBLESHOOTING.md](docs/TROUBLESHOOTING.md)。

| 现象 | 常见原因与处理 |
| --- | --- |
| 某系统应用未生效 / `PROFILE_MISMATCH` | 应用版本不在已适配清单内；会安全保持零 Hook，详见 [HYPEROS_PROFILES.md](docs/HYPEROS_PROFILES.md) |
| 浏览器授权跳转到 `/common/wrongplace` | 个人微软账号的 `nativeclient` 回调限制；改用 App 内 **Device Code 设备码登录** |
| 订阅拉取报 `EOF` / `HTTP 403` | 常见于机场拦截普通 HTTP 客户端；改用 App 内「从其他代理软件导入」或 `scripts/inject-proxy.sh --file <yaml>` |
| `独立代理` 开启后无流量 / 无法连接 | 运行 `/data/adb/service.d/m2od-proxy.sh health`（仅输出状态码与耗时，不泄露节点），检查 `provider_ok` 与 `listen` |
| 校验账本状态 | 运行 `/data/adb/m2od/bin/m2od-core verify-ledger --config /data/adb/m2od/m2od-core.json` |
| 停用与回滚 | 关闭 LSPosed 作用域 → 设置页停止核心；如需彻底禁用开机自启，移除或禁用 `/data/adb/service.d/m2od-core.sh` 与 `m2od-proxy.sh` |

---

## 架构与目录结构

核心服务仅监听本机回环 `127.0.0.1:16888` 并强制校验 `X-MiCloud-Local-Key`。详细设计见 [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md)。

| 路径 | 说明 |
| --- | --- |
| `cmd/m2od-core/` | 核心守护进程与诊断命令（`serve` / `probe` / `verify-ledger`） |
| `internal/config/`, `internal/auth/`, `internal/cache/` | `0600` 私密配置、OAuth2 Device Code/PKCE/`rclone` 导入、双层本地缓存 |
| `internal/netdial/` | DoH 优选、TLS 测速、代理健康探针（`ProxyHealth`）与多 TCP 传输层 |
| `internal/provider/` | `StorageProvider` 抽象、`onedrive` 与 `webdav` 后端 |
| `internal/ledger/`, `internal/protocol/` | 增量账本（`WriteDelta`）、SHA-1 去重与各小米云服务协议适配 |
| `internal/httpapi/` | 回环 HTTP 路由、脱敏请求日志与 `/local/admin/*` 接口 |
| `android/` | 模块化 Miuix 管理端（`ManagerActivity` + `Home/Apps/SettingsTabView` + `ManagerSheets`）、LSPosed 适配、手机端相册开关刷新（`NativeAlbumsSync`/`Tool`）与打包脚本 |
| `scripts/`, `tools/` | 构建、秘密扫描、`m2od-proxy.sh`、`inject-proxy.sh`、代理配置模板及辅助脚本 |
| `docs/` | [安装配置指南](docs/OPEN_SOURCE_SETUP.md) · [独立代理指南](docs/PROXY_SETUP.md) · [排错手册](docs/TROUBLESHOOTING.md) · [架构说明](docs/ARCHITECTURE.md) · [HyperOS 适配档](docs/HYPEROS_PROFILES.md) |

---

## 从源码构建与测试

### 构建环境要求

- Go `1.25`
- Python `3`
- JDK `21`
- Android SDK Platform `35`、Build Tools `35.0.0`
- Android NDK `28.2.13676358`
- `xposed-api-82.jar`（通过 `M2OD_XPOSED_API` 指定，或放入 `android/libs/xposed-api-82.jar`）

### 运行检查与测试

```sh
go vet ./...
go test -race ./...
sh scripts/secret-scan.sh
sh -n scripts/m2od-proxy.sh && bash -n scripts/inject-proxy.sh
```

CI（`java-unit-tests`）同时在纯 JDK 21（`--release 8`）下运行 7 个独立 Java 单测（含部署回滚、代理盲导入配置、相册开关过滤、下载校验与协议解析）。

### 构建核心与 APK

务必**先编译 Go 核心**再打包 APK，否则产物中不会包含 `lib/arm64-v8a/libm2od_core.so`：

```sh
sh scripts/build-core.sh
M2OD_XPOSED_API=/path/to/xposed-api-82.jar python3 android/build.py
```

- 无本地密钥构建对齐未签名 APK：附加 `--unsigned` 参数（`python3 android/build.py --unsigned`）。
- 覆盖升级已有本地签名安装：通过 `M2OD_SIGNING_DIR` 指向原有 `.signing/` 目录（切勿提交任何签名密钥到 Git）。
- 构建完成后核验核心库已打包：

```sh
unzip -l android/build/micloud2onedrive-*.apk | grep 'lib/arm64-v8a/libm2od_core.so'
```

---

## 路线图

- [x] 单包一体化（UI + LSPosed + 纯 Go `m2od-core`）
- [x] App 内 Microsoft Device Code 登录流与 WebDAV 后端
- [x] 官方语义 SHA-1 去重、`WriteDelta` 增量快路径、低内存上限与日志轮转
- [x] 独立无 TUN `mihomo` 代理（`routing-mark: 0x20000` 防套娃、缩略图 CDN 修复、App 内一键盲导入与脱敏健康探针）
- [x] `OwnerEdits` 热开关（仅改账本不删原文件）
- [x] 手机端免电脑刷新 `gallery-native-albums.json`（`app_process` + 只读 `SQLiteDatabase`）
- [x] 控制中心 UI 与 `ManagerActivity` 模块化拆分（含冷启动自动重试与自愈横幅）
- [ ] 发布 `v0.9.2-alpha` Release 并补充脱敏 UI 截图
- [ ] 录音机、笔记与真实 WebDAV 服务端端到端回归测试矩阵
- [ ] 更多 HyperOS / 机型应用版本适配档（欢迎社区 PR）
- [ ] `S3` `StorageProvider` 后端与非相册大文件分块上传

---

## 免责声明、隐私与许可

- 本项目仅供学习研究与个人自托管备份使用，与小米公司及微软公司无任何关联。
- 提交 Issue / PR 时请**切勿**附上订阅链接、节点配置、Token、Client ID、账密、签名文件、个人邮箱、设备序列号、未脱敏日志或私密相册名称。
- 开源协议：[MIT License](LICENSE) · 第三方致谢：[NOTICE](NOTICE) · 安全报告：[SECURITY.md](SECURITY.md) · 参与贡献：[CONTRIBUTING.md](CONTRIBUTING.md)。
