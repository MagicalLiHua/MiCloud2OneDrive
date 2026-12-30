# 独立无 TUN 代理加速指南（OneDrive 专用）

在国内网络环境下，OneDrive 直连受跨境链路波动影响较大。`MiCloud2OneDrive` 支持部署一个**仅监听本机回环 `127.0.0.1:17890`、不占用 Android VPN/TUN 槽位**的独立 `mihomo` 进程，专门承载 OneDrive 流量，让你手机上的 FlClash / ClashMeta 等日常代理软件继续自由开关、互不冲突。

> [!IMPORTANT]
> **隐私与安全原则**
> - 本项目**不内置**任何节点、订阅链接或代理凭据，也不会把你的配置上传或写入日志。
> - `/data/adb/m2od/proxy/config.yaml` 与 `/data/adb/m2od/proxy/providers/onedrive.yaml` 权限均为 `0600`（仅 `root` 可读）。
> - App 内的「独立代理（OneDrive）」面板只读取状态 flags 与节点数量，**绝不读取或展示**任何节点域名、密码、UUID 或订阅链接。

---

## 工作原理

1. **严格域名隔离**：仅将 OneDrive / Microsoft 认证与内容分发域名（含缩略图 CDN `svc.ms`、`spo-msedge.net`）路由至代理组，其余所有域名匹配 `MATCH,REJECT`，防止被误用为通用代理。
2. **不占 `VpnService` 槽位**：`tun.enable: false`，其他代理 App 可照常开启或关闭。
3. **内核级防套娃（`routing-mark: 131072` / `0x20000`）**：复用 Android `netd` 原生 `protectedFromVpn` 标记位，使 `mihomo` 的出站连接直接跳过 `tun0` 走物理网卡（Wi-Fi 与蜂窝流量自动跟随默认网卡，无需在 FlClash 中手动配分流规则）。
4. **自动过滤与选路优化**：
   - `exclude-filter` 自动排除机场的“剩余流量 / 到期 / 官网 / 建议”等伪节点以及 `ipv6: false` 时的纯 IPv6 节点。
   - 扁平三层 `fallback`：`onedrive-vless-jp`（优先高吞吐 JP VLESS）→ `onedrive-vless` → `onedrive-sub`（其余有效节点自动兜底），避免嵌套 `url-test` 在某些版本的 `COMPATIBLE` 回落隐患。
5. **防静默回落直连**：`scripts/m2od-proxy.sh` 在 `type: file` 模式下，如果 `providers/onedrive.yaml` 缺失或为空会直接拒绝启动并报错。

---

## 方式一：App 内一键导入并自动优化（推荐）

前置条件：手机已放置官方 `MetaCubeX/mihomo` `android-arm64-v8` 可执行文件至 `/data/adb/m2od/proxy/mihomo`（权限 `0700`，务必核对官方 SHA-256）。

1. 打开 **MiCloud2OneDrive → 设置 → 独立代理（OneDrive）**。
2. 点击 **「从其他代理软件导入」**，按提示选择来源：
   - **从已安装代理 App 盲提取**：支持检测 `ClashMetaForAndroid`（`com.github.metacubex.clash.meta`）与 `FlClash`（`com.follow.clash`）本地缓存配置中的 `proxies:` 段；全程在 Root Shell 本机无回显提取，不显示、不记录任何节点信息。
   - **从本地 YAML 文件导入**：通过系统文件选择器选择你自己导出的任意 Clash/mihomo YAML 配置文件。
3. App 会自动：
   - 生成带 `tun.enable: false`、`routing-mark: 131072`、`exclude-filter`、`fallback` 优先组及完整 OneDrive 域名白名单（含 `svc.ms`、`spo-msedge.net`）的 `config.yaml`；
   - 执行 `mihomo -t` 校验通过后再原子替换；
   - 重启 `m2od-proxy.sh`；
   - 自动将 `m2od-core` 的网络设置切为 `proxyUrl: http://127.0.0.1:17890`、`dohPreset: "system"`、`downloadConcurrency: 8` 并执行 `netprobe` 测速验证。

> 提示：导入完成后，建议关闭源 `ClashMeta` App（如果它只用于 OneDrive），`FlClash` 则可正常保留开关。

---

## 方式二：电脑端脚本导入（`scripts/inject-proxy.sh`）

1. 先将验证过 SHA-256 的官方 `mihomo` 放到手机 `/data/adb/m2od/proxy/mihomo`（`0700`），并推送 [m2od-proxy.sh](../scripts/m2od-proxy.sh) 到 `/data/adb/service.d/m2od-proxy.sh`（`0755`）。
2. **离线 YAML 模式（强烈推荐，避开机场 UA/一次性链接限制）**：
   ```sh
   sh scripts/inject-proxy.sh --file /path/to/exported.yaml
   ```
3. **订阅链接模式**（输入隐藏，不进 shell 历史，自动解析 `clash://` / `clashmeta://` / `mihomo://` / `flclash://` 深链）：
   ```sh
   sh scripts/inject-proxy.sh
   ```

---

## 常用验证与排错

- **查看状态**：`/data/adb/service.d/m2od-proxy.sh status`（只输出 `running:<pid>`/`stopped`、`provider_ok` 和 `listen`，不显示节点或订阅信息）。
- **健康检查**：`/data/adb/service.d/m2od-proxy.sh health` 会检查进程、回环监听、provider，并（若设备有 `curl`）经回环代理请求 Microsoft 登录探针；输出仅有状态码和耗时。
- **重启代理**：`/data/adb/service.d/m2od-proxy.sh restart`。也可用 `start`/`stop`；`boot` 子命令保留开机完成后等待启动，不带参数等同 `start`。
- **健康结果含义**：`healthy` 表示探针和可选小样本下载成功；`slow` 表示样本速度低于阈值；`unreachable` 表示连接、TLS、超时、HTTP 或样本失败；`unconfigured` 表示未设置代理地址。
- **确认防套娃**：开启 FlClash 后执行 `ip route get 1.1.1.1 mark 0x20000`，应显示 `dev wlan0`（或蜂窝网卡），而无标记 `ip route get 1.1.1.1` 显示 `dev tun0`。
- **确认域名隔离**：`curl -x http://127.0.0.1:17890 https://example.com/` 应在数毫秒内被拦截；`https://login.microsoftonline.com/` 正常返回 `302`。
- **订阅拉取报 `EOF` / `HTTP 403`**：许多机场屏蔽普通 HTTP 客户端或使用一次性导入链接，直接改用**离线 `--file` 模式**或 App 内「从其他代理软件导入」即可彻底解决。
- **切回直连**：在 App「独立代理（OneDrive）」中点击「停止并暂停」，然后在「网络加速与测速」中清除代理地址并重新运行「一键优选」（DoH + 加速节点）。
