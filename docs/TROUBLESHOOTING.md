# 常见问题与排错指南（Troubleshooting）

提交 Issue 前，建议先对照下表自查；若需反馈，请使用 App 内「设置 → 排查与帮助 → **复制脱敏摘要**」，**切勿**在公开 Issue 中粘贴账号邮箱、Azure Client ID、订阅链接、节点配置、token 或包含隐私路径的日志。

---

## 相册同步相关

| 现象 | 常见原因 | 处理方式 |
| --- | --- | --- |
| 云端视频缩略图加载失败，提示下载原片（日志 `stream stage=open status=502 thumb=true`） | 使用独立 `mihomo` 代理时，规则漏掉了 OneDrive 缩略图 CDN 域名 **`svc.ms`** 或 **`spo-msedge.net`** | 更新到最新 [proxy-config.template.yaml](../scripts/proxy-config.template.yaml)（或用 App 内「从其他代理软件导入」重新生成配置），确保规则包含 `DOMAIN-SUFFIX,svc.ms,OneDrive` 与 `DOMAIN-SUFFIX,spo-msedge.net,OneDrive` 并重启代理 |
| 大视频（如 100–300 MB）传完后卡住或反复重试 | 小米相册客户端有约 **210 秒** 的硬 HTTP 超时；旧版本在同步等待整片读回校验时会超时中断 | 升级至包含单飞异步校验（`51294df`+）的版本；直连极慢时建议使用[独立无 TUN 代理](PROXY_SETUP.md) |
| 某相册持续返回 `HTTP 503`（`GALLERY_CLAIMS_INVALID`），并出现在 `excludedAlbumIds` | 该相册历史账本中存在**缺少 `sha1` / `size`**，或文件名包含**未归一化组合音标字符（如 `U+0325`）**的记录，`BuildScopedClaims` 为保护其他健康相册将其隔离 | 先确认该相册待同步项是否已在其他健康相册完成备份；如需解除隔离，建议在相册中整理/改名引起碰撞的历史文件，勿随意放宽 `foldable()` 防碰撞检查 |
| 新建或特殊相册持续返回 `503`（`GALLERY_ALBUM_UNBOUND`） | 该相册尚未绑定到 `/data/adb/m2od/gallery-albums.json`（没有对应的 OneDrive 目录） | 在 OneDrive `MiCloud/gallery/albums/` 创建对应文件夹并按 `AlbumMap` 格式绑定后重新同步；若为其他相册的完全重复项，可直接清理重复副本 |
| 单个文件一直不上传且无报错 | **同名不同内容冲突**（目标相册已存在同名但 SHA-1 不同的已同步文件），`dedup.go` 为防覆盖丢图主动拦截 | 在相册中给冲突文件改名，或确认保留其中一份 |
| 相册页显示仍有数百条“待同步” | 多数属于你在小米相册中**已关闭自动备份**的相册（`attributes=64`），并非上传失败 | 可在相册云同步管理中核对实际开启自动备份的相册；本版本不会强行上传你关闭备份的相册 |
| 仍有少量 `localFlag=8` / `.lsa` / `.lsav` 文件未同步 | 这些是**小米私密相册加密文件**（`serverId=1000`、`secretKey` / `encryptInfo`），本项目按安全红线严格保持仅存本地 | **切勿**将 `.lsa`/`.lsav` 移入普通 `DCIM` 目录或上传；请在小米相册「私密相册」内自行管理 |
| 跨相册批量去重时速度约 `6–8 s/条` | 为保护数万张相册账本不因断电/杀进程损坏，`ledger.publish` 对每条增量帧保留完整的写后读回校验（5 次串行 Graph RTT） | 属正常现象；历史积压一次性清完后，日常拍照几乎无感。若开启代理可获得更稳定 RTT |

---

## 代理与网络相关

| 现象 | 常见原因 | 处理方式 |
| --- | --- | --- |
| 开启 VPN/代理后直连延迟反而暴涨数倍 | `m2od-core` 仍保留了直连时代的 `alidns` DoH 与优选 `candidateIps` | 走代理时将 `dohPreset` 设为 `system` 并清空 `candidateIps`（App 内「一键导入代理」会自动设置） |
| 订阅链接导入后 `providers/` 为空，报 `EOF` 或 `HTTP 403` | 机场屏蔽普通客户端 UA 或使用一次性导入链接 | 改用 App 内「从其他代理软件导入」或 `sh scripts/inject-proxy.sh --file <导出yaml>` 离线模式 |
| 同时开启 FlClash 等 VPN 时担心套娃双层代理 | 普通 `root` 进程无标记流量会被 `tun0` 接管 | 使用本仓库配置（已内置 `routing-mark: 131072` / `0x20000`），内核会直走物理网卡绕开 `tun0` |
| 测速 `netprobe` 首次启动后报 `CONNECT_FAILED` | `mihomo` 初次启动正在做健康检查挑选节点 | 等待 5～10 秒后重新运行一次 `netprobe` 即可 |

---

## 内存、日志与授权

- **后台内存占用**：新版本默认配置 `GOGC=50` 与 `GOMEMLIMIT=256MiB`（未显式设置环境变量时生效），39,000+ 项图库长跑 RSS 稳定在约 `255 MB`。如需进一步收紧，可在启动环境显式设置 `GOMEMLIMIT`。
- **日志体积**：`m2od-core.log` 在启动/重启时若超过 `2 MiB` 会自动轮转为 `m2od-core.log.old`。
- **OAuth 过期**：使用微软 Device Code / PKCE 登录时，若 `ttlMs` 为 `0` 且 `hasRefresh=true`，下一次 OneDrive 请求（如打开相册或查询配额）会自动续期并写回 `oauth.json`。
- **安全红线**：若模块未生效，请检查 LSPosed 是否正确勾选允许的 7 个作用域，**永不勾选** `com.miui.passwords`、`com.xiaomi.finddevice`、`com.xiaomi.account`。
