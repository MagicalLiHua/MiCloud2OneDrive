# MiCloud2OneDrive (`m2od`)

将小米云服务（相册、笔记/待办、录音机、空间概览、应用备份等）无缝切换至 **OneDrive** 的开源一体化方案：**一个签名 APK** 内置管理界面、LSPosed 轻适配层与纯 Go 编译的 `arm64` 核心服务（`m2od-core`），无需 Termux，无需旧版第三方备份 App，**不内置任何第三方 Client ID 或密钥**。

> Consolidated pure-Go core (`m2od-core`) + LSPosed thin adapter packaged as a single Android APK to back up Xiaomi Cloud services to OneDrive (with an extensible `StorageProvider` interface). Zero hardcoded credentials; users bring their own Azure App Client ID or `rclone` authorization.

---

## 核心特性

- **单包一体化**：UI 管理端 + LSPosed Hook + `m2od-core`（Go 1.25 标准库零外部依赖，`GOOS=android GOARCH=arm64` 原生 DNS 链接，约 `8.6 MiB`）全部打包在一个 APK 内。
- **零硬编码凭据 & 设备码首选**：默认提供 **Microsoft Device Code 设备码登录**（免回调 URL，彻底避开 `/common/wrongplace`），同时保留 Azure PKCE 与个人 `rclone authorize "onedrive"` token / `rclone.conf` 单段导入；凭据仅以 `0600` 权限保存在本机 `/data/adb/m2od/oauth.json`。
- **双存储后端（OneDrive + WebDAV）**：`StorageProvider` 现已内置 **OneDrive**（`global` / `21vianet`）与纯 Go 标准库 **WebDAV**（支持 Alist / 坚果云 / 群晖 NAS / Nextcloud，含严格路径囚禁、流式分块上传、Basic Auth 禁重定向泄露与配额查询）。
- **国内免代理直连加速（`internal/netdial` + 多 TCP 分片 + 双层缓存）**：
  - 内置 `阿里 DoH`（`dns.alidns.com/resolve`）与 `腾讯 DoH`（`doh.pub/dns-query`）一键预设，支持自定义 HTTPS DoH 与可选代理（HTTP/HTTPS/SOCKS5/SOCKS5H）。
  - 「一键测速并自动优选」并行对比系统 DNS 与 DoH 双栈 `A/AAAA` 节点 TLS 握手延迟（严格保留 SNI 与完整证书校验，失败自动回退系统 DNS），并支持 `512 KiB` `Range` 吞吐测速排序（`OptimizeWithOptions`）。
  - **大文件（`>= 4 MiB`）多 TCP HTTP/1.1 并行 `Range` 分片下载 + 多 IP 轮询分散**：`>= 16 MiB` 自动启用 `4 MiB` 分片（并发 `1–8` 可调，默认 `4`，内存严格有界 `<= 并发 × 2–4 MiB`，支持 `If-Match` `ETag` 校验与 `401/403` 签名链接刷新）；控制面 `graph.microsoft.com` 保留 HTTP/2 多路复用。
  - **本地双层 `0600` 缓存**：`StateCache`（元数据快照本地持久化，重启毫秒级加载并异步刷新）与 bounded 磁盘 `LRU` 媒体缓存（默认 `200 MiB`，支持 `关闭 / 100 / 200 / 500 MB` 热更新与一键清空，缩略图与最近查看媒体秒开）。
- **直观易用的管理端 UI（`0.9.1-alpha`）**：
  - 设置页顶部「运行总览」实时显示核心服务、开机自启、云端存储授权剩余时间与网络加速状态；未就绪时自动显示 1-2-3 快速开始引导条，全部去黑话重构为清晰分组；实时展示相册同步配置/生效状态与原因码，代理设置支持留空保留与显式清除。
- **小米云服务兼容与原生体验**：
  - 相册稳态同步、云端目录 1:1 映射、大文件（`> 8 MiB`）`upload-session-safe` 流式上传与读回校验。
  - 便签/待办与图片附件同步、录音机同步、`records/detail` 双源合并（OneDrive 覆盖相册/录音机/笔记，其余保留小米原生云空间）。
  - 首页「各服务运行状况」卡片支持读取 HyperOS 4 `dumpsys content`（`awk` 白名单脱敏解析），并在首次 Root 授权后打开应用自动刷新。
- **可扩展后端接口**：Phase 1 实现 `StorageProvider` + OneDrive（支持 `global` 与 `21vianet`），后续可扩展 WebDAV / S3。

## 安全红线（永久排除）

**永不勾选、永不 Hook、永不代理、永不调度**以下三个系统应用：
- `com.miui.passwords`（小米密码）
- `com.xiaomi.finddevice`（查找设备）
- `com.xiaomi.account`（小米账号）

所有控制面流量仅监听 `127.0.0.1:16888` 并校验本机随机生成的 `X-MiCloud-Local-Key`；日志仅记录模板路由，不打印密钥、token、文件路径、账号或设备标识。

## 实测参考（`0.8.4-alpha`，国内免代理直连）

在测试机（HyperOS 4 / Android 17，国内移动网络直连）上的实测结果：

- **TLS 握手延迟（一键优选：阿里 DoH + 节点竞速）**：
  - `login.microsoftonline.com`：`1287 ms → 303 ms`（`-76%`）
  - `graph.microsoft.com`：`360 ms → 290 ms`（`-19%`）
  - `my.microsoftpersonalcontent.com`：`793 ms → 222 ms`（`-72%`）
- **真实 `8.8 MB` 视频下载耗时（无代理）**：
  - 单流 `c=1`：`37.25 s`（`236 KB/s`）
  - `c=4`（HTTP/2 单 TCP 复用）：`39.80 s`（`221 KB/s`）
  - **`c=4`（独立多 TCP HTTP/1.1 分片）**：**`10.85 s`（`811 KB/s`，约 `3.43×`）**

## 状态与目录结构

当前版本：**`0.9.1-alpha`**（已完成 Wave 1/2 深度修复：修复相册上传会话 ID 长度不匹配、OneDrive 多域名重定向与 Graph `Range` 协议错误、直连 `206` 空地址崩溃、状态缓存世代隔离与账号隔离、热更新并发竞态、Device Code 无锁轮询与事务提交、WebDAV 流式超时与双根目录、`netdial` 节点冷却/TLS 会话复用、Android 10 GB+ `Content-Length` 与部署失败自动回滚等；已通过全量 `go test -race`、Java 回归测试、Android `arm64` NDK 编译与 APK 签名校验，待接回手机验收 `0.9.1-alpha`）。

| 路径 | 说明 |
| --- | --- |
| `cmd/m2od-core/` | 核心守护进程入口与离线诊断命令（`serve` / `probe` / `verify-ledger`） |
| `internal/config/`, `internal/auth/`, `internal/netdial/`, `internal/cache/` | `0600` 配置、OAuth2 Device Code/PKCE/`rclone` 导入、DoH 节点优选/多 IP 轮询/吞吐测速、双层本地缓存 |
| `internal/provider/`, `internal/provider/onedrive/`, `internal/provider/webdav/` | `StorageProvider` 接口、纯 Go OneDrive（多 TCP 自适应 `Range`）与 WebDAV 后端 |
| `internal/ledger/`, `internal/protocol/` | 账本、流式暂存、`gallery`/`notes`/`sfs`/`status`/`pdc`/`appbackup` 协议 |
| `internal/httpapi/` | 回环 HTTP 路由与 `/local/admin/*` 管理接口 |
| `android/` | Miuix 风格管理端 UI（含运行总览与 1-2-3 引导）、LSPosed 轻适配层与无 Gradle 打包脚本 |
| `docs/` | [安装配置指南](docs/OPEN_SOURCE_SETUP.md) · [架构说明](docs/ARCHITECTURE.md) · [HyperOS 适配档](docs/HYPEROS_PROFILES.md) |
| `scripts/`, `tools/` | 核心编译与秘密扫描脚本、`export_native_albums.py` 只读相册开关导出工具 |

## 快速构建与检查

依赖：Go 1.25、Python 3、JDK 21、Android SDK platform 35、Build Tools 35.0.0、NDK 28.2.13676358、`xposed-api-82.jar`。

```sh
# 1. Go 静态检查与竞态测试
go vet ./...
go test -race ./...
sh scripts/secret-scan.sh

# 2. 编译 Android arm64 核心二进制 (build/libm2od_core.so)
sh scripts/build-core.sh

# 3. 打包并签名 APK（将 xposed-api-82.jar 放到 android/libs/ 或通过 M2OD_XPOSED_API 指定）
M2OD_XPOSED_API=/path/to/xposed-api-82.jar python3 android/build.py
```

如需升级已有自签名的本地安装，可通过 `M2OD_SIGNING_DIR` 指向原有 `.signing/` 目录（切勿提交任何签名文件到 Git）。

## 快速上手

完整步骤与回滚清单请看 [docs/OPEN_SOURCE_SETUP.md](docs/OPEN_SOURCE_SETUP.md)：
1. 安装带 `lib/arm64-v8a/libm2od_core.so` 的完整 APK，在 LSPosed 中仅勾选文档允许的 7 个作用域（**严禁勾选 3 个安全红线应用**）。
2. 打开 App →「设置」→「部署并启动 `m2od-core`」。
3. 「连接 OneDrive」：填写自己的 Azure App Client ID 或导入个人 `rclone` 授权。
4. 「直连网络测速」→「一键优选并应用（DoH + 加速节点）」，按需调整上传分块（`1.25–10 MiB`）与大文件下载并发（`1–8`）。

## 路线图

- [x] App 内直接集成 Microsoft Device Code 登录流
- [x] `WebDAV` `StorageProvider` 后端（支持 Alist / 坚果云 / 群晖 / Nextcloud）
- [x] 设置页实时状态总览、1-2-3 引导、本地双层缓存、多 IP 轮询与吞吐测速接口
- [ ] `gallery-native-albums.json` 机上自动定时刷新（已提供主机只读脚本 `tools/export_native_albums.py`）
- [ ] `S3` `StorageProvider` 实现
- [ ] 非相册大文件 `BlobEngine` 分块上传与 `appbackup` 清理回放
- [ ] 将 `Optimize` 吞吐测速样本探测接入 `netprobe/optimize` 默认 UI 开关

## 免责声明与许可

- 本项目仅供学习研究与个人数据自托管备份使用，与小米公司及微软公司无任何关联。请在充分理解风险并保留独立备份的前提下使用。
- 开源协议：[MIT License](LICENSE)；第三方致谢（含 `quickxorhash` 与 OneDrive 协议约定说明）：[NOTICE](NOTICE)。
- 安全漏洞报告与隐私边界：[SECURITY.md](SECURITY.md)。
