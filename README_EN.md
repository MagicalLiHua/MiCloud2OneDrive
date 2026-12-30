# MiCloud2OneDrive (`m2od`)

[![CI](https://github.com/MagicalLiHua/MiCloud2OneDrive/actions/workflows/ci.yml/badge.svg)](https://github.com/MagicalLiHua/MiCloud2OneDrive/actions/workflows/ci.yml)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)
[![Platform](https://img.shields.io/badge/Android-arm64%20%7C%20HyperOS-green.svg)](docs/HYPEROS_PROFILES.md)

English | [简体中文](README.md)

An open-source, single-APK solution that redirects Xiaomi Cloud backup services (Gallery, Notes/Todos, Recorder, Storage Overview, App Backup) to **OneDrive** (or **WebDAV**). It bundles a Miuix-style manager UI, a thin LSPosed adapter, and a pure-Go `arm64` core daemon (`m2od-core`)—with zero Termux dependency, zero legacy backup-app dependency, and **zero hardcoded Client IDs, tokens, or proxy nodes**.

---

## Key Features

- **Single-APK Consolidation**: Manager UI + LSPosed hooks + pure-Go `m2od-core` (Go 1.25 stdlib only, `GOOS=android GOARCH=arm64` native DNS) shipped inside one signed APK.
- **Bring Your Own Auth**: Supports **Microsoft Device Code** login (no redirect URI hassles), Azure PKCE, and personal `rclone` import. Credentials live strictly on-device in `/data/adb/m2od/oauth.json` (`0600`).
- **OneDrive & WebDAV Backends**: Extensible `StorageProvider` supporting OneDrive (`global` / `21vianet`) and pure-Go WebDAV (Alist, Nextcloud, Synology NAS, Jianguoyun) with jailed paths, streaming uploads, and safe auth handling.
- **Official-Style SHA-1 Instant Dedup & Low-Memory Core**:
  - Implements Gallery `POST /user/full` SHA-1 deduplication with an `O(1)` content index and bounded `StatByID` TTL cache: same-album duplicates ACK read-only, cross-album duplicates write metadata-only reuse rows (0 duplicate upload bytes).
  - `WriteDelta` fast path avoids cloning the full 39k+ item snapshot on delta frames; defaults to `GOGC=50` + `GOMEMLIMIT=256MiB` (`~255 MB` steady RSS on a 39,800-item gallery, down 47% from `486 MB`) with `2 MiB` log rotation.
  - Single-flight detached readback verification survives Xiaomi Gallery's hard `210 s` HTTP timeout on large videos.
- **Dual Network Acceleration**:
  - **Direct (No Proxy)**: DoH presets (AliDNS / DNSPod), parallel TLS endpoint racing, multi-TCP HTTP/1.1 `Range` downloads for large files, and a bounded `200 MiB` local LRU media cache.
  - **Standalone TUN-less `mihomo` Proxy (Optional)**: Blindly import `proxies:` from installed Clash-compatible apps (`ClashMetaForAndroid` / `FlClash`) or a local YAML file directly inside the Manager UI, without displaying or logging secrets. Routes only Microsoft/OneDrive domains (including thumbnail CDNs `svc.ms` & `spo-msedge.net`), rejects everything else, and uses Android `netd`'s `routing-mark: 0x20000` (`protectedFromVpn`) to bypass other VPN apps with zero double-proxying.
- **Strict Security Redlines (Never Hooked / Never Proxied)**:
  - `com.miui.passwords`
  - `com.xiaomi.finddevice`
  - `com.xiaomi.account`
  - Encrypted Xiaomi Private/Secret album items (`serverId=1000`, `attributes & 16`, `secretKey`, `encryptInfo`, `.lsa` / `.lsav`) remain fail-closed and local-only by default.

---

## Verified On-Device Results (Xiaomi 14 / Gallery 4.3.1.18)

- **Full Gallery Sync**: `39,817` synced items (`localFlag=0`), `0` pending items across all auto-backup albums; cross-album duplicates cleared via metadata-only SHA-1 dedup.
- **Large Video & Thumbnails**: `242 MB` video uploaded end-to-end in `< 55 s` via standalone proxy; video thumbnails **18/18 `200 OK`** and LRU-cached after adding `svc.ms` & `spo-msedge.net`.
- **Memory Stability**: `m2od-core` steady RSS dropped from `486 MB` to **`~255 MB` (-47%)** over a 30+ minute run; `mihomo` uses `~44 MB`.
- **VPN Coexistence**: Verified in-kernel via `ip route get 1.1.1.1 mark 0x20000` (`dev wlan0`) vs unmarked (`dev tun0` via FlClash).

---

## Build & Test

Requirements: Go 1.25, Python 3, JDK 21, Android SDK platform 35, Build Tools 35.0.0, NDK 28.2.13676358, `xposed-api-82.jar`.

```sh
go vet ./...
go test -race ./...
sh scripts/secret-scan.sh
sh scripts/build-core.sh
M2OD_XPOSED_API=/path/to/xposed-api-82.jar python3 android/build.py
```

Documentation (Chinese): [Setup Guide](docs/OPEN_SOURCE_SETUP.md) · [Standalone Proxy Guide](docs/PROXY_SETUP.md) · [Troubleshooting](docs/TROUBLESHOOTING.md) · [Architecture](docs/ARCHITECTURE.md) · [HyperOS Profiles](docs/HYPEROS_PROFILES.md).

## Disclaimer & License

- Personal research & self-hosted backup tool; unaffiliated with Xiaomi or Microsoft. Always maintain independent backups.
- [MIT License](LICENSE) · [NOTICE](NOTICE) · [SECURITY.md](SECURITY.md) · [CONTRIBUTING.md](CONTRIBUTING.md).
