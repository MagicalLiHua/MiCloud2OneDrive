# MiCloud2OneDrive (`m2od`)

[![CI](https://github.com/MagicalLiHua/MiCloud2OneDrive/actions/workflows/ci.yml/badge.svg)](https://github.com/MagicalLiHua/MiCloud2OneDrive/actions/workflows/ci.yml)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)
[![Platform](https://img.shields.io/badge/Android-arm64%20%7C%20HyperOS-green.svg)](docs/HYPEROS_PROFILES.md)

[English](README_EN.md) | 简体中文

将小米云服务（相册、笔记/待办、录音机、空间概览、应用备份等）无缝切换至 **OneDrive** 的开源一体化方案：**一个签名 APK** 内置管理界面、LSPosed 轻适配层与纯 Go 编译的 `arm64` 核心服务（`m2od-core`），无需 Termux，无需旧版第三方备份 App，**不内置任何第三方 Client ID、密钥或代理节点**。

---

## 核心特性

- **单包一体化**：Miuix 风格管理端 UI + LSPosed Hook + `m2od-core`（Go 1.25 标准库零外部依赖，`GOOS=android GOARCH=arm64` 原生 DNS 链接）全部打包在一个 APK 内。
- **零硬编码凭据 & 设备码首选**：默认提供 **Microsoft Device Code 设备码登录**（免回调 URL，避开 `/common/wrongplace`），同时支持 Azure PKCE 与个人 `rclone` 导入；凭据仅以 `0600` 权限保存在本机 `/data/adb/m2od/oauth.json`。
- **双存储后端（OneDrive + WebDAV）**：`StorageProvider` 内置 **OneDrive**（`global` / `21vianet`）与纯 Go 标准库 **WebDAV**（Alist / 坚果云 / 群晖 NAS / Nextcloud，严格路径囚禁、流式分块上传、禁重定向泄露 Basic Auth）。
- **官方语义 SHA-1 秒传去重 & 低内存稳态同步**：
  - 按小米相册原生 `POST /user/full` 协议实现 **SHA-1 去重**（`O(1)` 内容索引 + `StatByID` 有界 TTL 缓存）：同相册重复零写入 ACK，跨相册重复仅写元数据复用已有远端对象（0 字节重复上传），严格隔离私密相册、隐藏项与墓碑。
  - `WriteDelta` 增量快路径消除全量快照 map 拷贝，默认 `GOGC=50` + `GOMEMLIMIT=256MiB`（39,000+ 项图库长跑 RSS 稳在约 `255 MB`）与 `2 MiB` 日志自动轮转。
  - 大文件（如 `242 MB` 视频）支持单飞异步读回校验，跨过小米相册 `210 s` 硬 HTTP 超时不断流。
- **双模式网络加速（国内免代理直连 + 独立无 TUN 代理）**：
  - **免代理直连**：内置阿里/腾讯 DoH 预设、节点 TLS 优选、大文件多 TCP HTTP/1.1 并行 `Range` 分片下载与本地双层 `0600` 缓存（`200 MiB` 有界 LRU，默认可调/清空）。
  - **独立无 TUN `mihomo` 代理（可选，强烈推荐国内大文件用户）**：支持在 **App 内一键从 ClashMeta / FlClash / 本地 YAML 盲提取并自动优化**（见 [docs/PROXY_SETUP.md](docs/PROXY_SETUP.md)），仅代理 OneDrive/微软域名（含缩略图 CDN `svc.ms`、`spo-msedge.net`），其余域名毫秒级拦截；通过 `routing-mark: 0x20000` 内核级绕开 FlClash 等系统 VPN，不占 `VpnService` 槽位、零套娃。
- **安全红线（永久排除）**：**永不勾选、永不 Hook、永不代理、永不调度**以下应用与私密数据：
  - `com.miui.passwords`（小米密码）
  - `com.xiaomi.finddevice`（查找设备）
  - `com.xiaomi.account`（小米账号）
  - 小米私密相册加密文件（`serverId=1000`、`attributes & 16`、`secretKey`、`encryptInfo`、`.lsa` / `.lsav`）默认严格 fail-closed 仅留本地。

---

## 真机实测（Xiaomi 14 / Gallery 4.3.1.18）

- **全库稳态同步**：`39,817` 项已同步（`localFlag=0`），所有开启自动备份的普通相册待同步清零；历史跨相册重复通过 SHA-1 秒传去重零字节复用。
- **大视频与缩略图**：`242 MB` 视频经独立代理端到端上传完成耗时 **`< 55 s`**；补齐 `svc.ms` / `spo-msedge.net` 规则后云端视频缩略图 **`18/18` 返回 `200 OK`** 并入本地缓存二次秒开。
- **内存优化**：启用 `WriteDelta` + `GOMEMLIMIT=256MiB` 后，后台长跑 30 分钟 `m2od-core` RSS 从 `486 MB` 降至并稳定在 **`~255 MB`（`-47%`）**；`mihomo` 常驻约 `44 MB`。
- **双代理共存**：内核 `ip route get 1.1.1.1 mark 0x20000` 直走物理网卡 `wlan0`，无标记流量正常走 FlClash `tun0`，双方可随时自由开关。
- **国内免代理直连参考**（移动网络）：阿里 DoH + 节点优选后 TLS 延迟 `login 1287→303 ms`、`graph 360→290 ms`、`my.microsoftpersonalcontent.com 793→222 ms`；`8.8 MB` 视频多 TCP `c=4` 下载约 `3.43×` 提速。

---

## 快速上手

完整步骤见 [docs/OPEN_SOURCE_SETUP.md](docs/OPEN_SOURCE_SETUP.md)、[docs/PROXY_SETUP.md](docs/PROXY_SETUP.md) 与 [docs/TROUBLESHOOTING.md](docs/TROUBLESHOOTING.md)：

1. 安装带 `lib/arm64-v8a/libm2od_core.so` 的完整 APK，在 LSPosed 中仅勾选允许的 7 个作用域（**严禁勾选 3 个安全红线应用**）。
2. 打开 App →「设置」→「部署并启动 `m2od-core`」。
3. 「云端存储账号」：使用自己的 Azure App Client ID 完成 **Device Code 登录**（或导入个人 `rclone` / 配置 WebDAV）。
4. 网络加速：
   - **免代理**：点击「网络加速与测速」→ 一键优选并应用；
   - **独立无 TUN 代理（推荐）**：放入官方 `mihomo` 至 `/data/adb/m2od/proxy/mihomo` 后，在 App「独立代理（OneDrive）」中点击 **「从其他代理软件导入」**，自动完成过滤、高速选路、`0x20000` 防套娃与 `netprobe` 测速（也可在电脑端运行 `sh scripts/inject-proxy.sh --file <yaml>`）。

---

## 目录结构

| 路径 | 说明 |
| --- | --- |
| `cmd/m2od-core/` | 核心守护进程入口与诊断命令（`serve` / `probe` / `verify-ledger`），默认启用移动内存上限 |
| `internal/config/`, `internal/auth/`, `internal/netdial/`, `internal/cache/` | `0600` 配置、OAuth2 Device Code/PKCE/`rclone` 导入、DoH 优选与吞吐测速、双层本地缓存 |
| `internal/provider/`, `internal/provider/onedrive/`, `internal/provider/webdav/` | `StorageProvider` 接口、OneDrive（多 TCP 自适应 `Range`）与 WebDAV 后端 |
| `internal/ledger/`, `internal/protocol/` | 崩溃一致性增量账本（`WriteDelta`）、SHA-1 去重与 `gallery` / `notes` / `sfs` / `status` / `pdc` / `appbackup` 协议 |
| `internal/httpapi/` | 回环 HTTP 路由（`127.0.0.1:16888`）与 `/local/admin/*` 管理接口 |
| `android/` | Miuix 风格管理端 UI（含运行总览与独立代理卡片/盲导入）、LSPosed 轻适配层与打包脚本 |
| `docs/` | [安装配置指南](docs/OPEN_SOURCE_SETUP.md) · [独立代理指南](docs/PROXY_SETUP.md) · [排错手册](docs/TROUBLESHOOTING.md) · [架构说明](docs/ARCHITECTURE.md) · [HyperOS 适配档](docs/HYPEROS_PROFILES.md) |
| `scripts/`, `tools/` | 编译与秘密扫描脚本、`m2od-proxy.sh`、`inject-proxy.sh`、`proxy-config.template.yaml`、`export_native_albums.py` |

## 本地构建与测试

依赖：Go 1.25、Python 3、JDK 21、Android SDK platform 35、Build Tools 35.0.0、NDK 28.2.13676358、`xposed-api-82.jar`。

```sh
go vet ./...
go test -race ./...
sh scripts/secret-scan.sh
sh scripts/build-core.sh
M2OD_XPOSED_API=/path/to/xposed-api-82.jar python3 android/build.py
```

如需覆盖升级已有自签名本地安装，可通过 `M2OD_SIGNING_DIR` 指向原有 `.signing/` 目录（切勿提交任何签名文件到 Git）。

## 路线图

- [x] App 内 Microsoft Device Code 登录流与 WebDAV 后端
- [x] 官方语义 SHA-1 秒传去重、`WriteDelta` 快路径、移动内存上限与 `2 MiB` 日志轮转
- [x] 独立无 TUN `mihomo` 代理（`routing-mark: 0x20000` 防套娃、`svc.ms` 缩略图修复、App 内一键盲导入与自动优化）
- [ ] `gallery-native-albums.json` 机上自动刷新与新相册一键绑定建档
- [ ] UI 进一步精修（首页配额分类占比条、相册待同步分类明细、`ManagerActivity` 模块化拆分）
- [ ] `S3` `StorageProvider` 实现与非相册大文件分块上传

## 免责声明与许可

- 本项目仅供学习研究与个人数据自托管备份使用，与小米公司及微软公司无任何关联。请在充分理解风险并保留独立备份的前提下使用。
- 开源协议：[MIT License](LICENSE) · 第三方致谢：[NOTICE](NOTICE) · 安全报告：[SECURITY.md](SECURITY.md) · 参与贡献：[CONTRIBUTING.md](CONTRIBUTING.md)。
