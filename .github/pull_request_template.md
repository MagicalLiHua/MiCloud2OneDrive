## 变更摘要
- 说明本次修改解决了什么问题、涉及哪些模块。

## 安全与开源检查清单
- [ ] 未提交任何密钥、keystore、密码、OAuth token、Client ID、订阅链接、节点配置或私人日志
- [ ] 未放宽 `com.miui.passwords` / `com.xiaomi.finddevice` / `com.xiaomi.account` 安全红线
- [ ] 未削弱 TLS 校验、SHA-1 校验、暂存检查、写后读回校验或 fail-closed 授权边界
- [ ] 本地已运行 `sh scripts/secret-scan.sh` 并通过

## 验证结果
- [ ] `go vet ./...` 与 `go test -race ./...`
- [ ] 相关 Java 单元测试 / Android 构建（如改动 `android/`）
- [ ] 真机验证情况（如有）
