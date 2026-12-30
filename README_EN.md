# MiCloud2OneDrive (`m2od`)

[![CI](https://github.com/MagicalLiHua/MiCloud2OneDrive/actions/workflows/ci.yml/badge.svg)](https://github.com/MagicalLiHua/MiCloud2OneDrive/actions/workflows/ci.yml)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)
[![Platform](https://img.shields.io/badge/Android-arm64%20%7C%20API%2029%2B-green.svg)](docs/HYPEROS_PROFILES.md)

English | [简体中文](README.md)

An open-source, single-APK solution that redirects Xiaomi Cloud backup services (Gallery, Notes/Todos, Recorder, Storage Overview, App Backup) to **OneDrive** or **WebDAV**.

One APK bundles the Miuix-style control center, a thin LSPosed adapter, and the pure-Go `arm64` core daemon (`m2od-core`)—with no Termux dependency, no legacy backup-app dependency, and **zero hardcoded Client IDs, tokens, keys, or proxy nodes**.

---

## Important Notes & Safety Boundaries

- **Hard Exclusions (never scope, hook, proxy, or schedule)**:
  - `com.miui.passwords`
  - `com.xiaomi.finddevice`
  - `com.xiaomi.account`
  - Encrypted Xiaomi Private/Secret album files (`serverId=1000`, `attributes & 16`, `secretKey`, `encryptInfo`, `.lsa` / `.lsav`) remain fail-closed and local-only.
- **Alpha Software**: Keep an independent copy of your data and test upload + restore with disposable files before switching over.
- **OwnerEdits Scope**: `OwnerEdits` (off by default) syncs in-app Gallery edits (rename, move, copy, album create/rename) strictly to the cloud ledger metadata. It **never** physically deletes original files stored on OneDrive.
- **Proxy Scope**: The optional standalone `mihomo` proxy runs TUN-less on `127.0.0.1:17890` strictly for `m2od-core` (including Gallery cloud thumbnails, photos, and videos fetched through `m2od-core`). It does not proxy the official OneDrive app or your browser.

---

## Key Features

- **Single-APK Control Center**: Inline core start/stop/restart, `[ Direct | DoH | Standalone Proxy ]` switcher, quota progress bar, quick action tiles, self-healing banners, zero-PC native album switch refresh, and inline chunk/concurrency/cache chips.
- **Bring Your Own Auth + Dual Storage Backends**:
  - **OneDrive** (`global` / `21vianet`): **Microsoft Device Code** flow (recommended; no redirect URI issues), Azure PKCE, and personal `rclone` import. Stored strictly in `/data/adb/m2od/oauth.json` (`0600`).
  - **WebDAV**: Pure-Go stdlib backend (Alist, Nextcloud, Synology NAS, Jianguoyun) with jailed paths, streaming uploads, and safe auth handling.
- **Official-Style Dedup & Low-Memory Ledger**: SHA-1 content deduplication (`O(1)` index + bounded `StatByID` TTL cache), `WriteDelta` fast path, mobile memory caps (`GOGC=50`, `GOMEMLIMIT=256MiB`), `2 MiB` log rotation, and detached readback verification for large uploads.
- **Dual Network Acceleration**:
  - **Direct**: AliDNS / DNSPod DoH presets, TLS endpoint racing (full SNI & certificate verification), multi-TCP HTTP/1.1 parallel `Range` downloads, and a bounded `200 MiB` local LRU media cache.
  - **Standalone TUN-less `mihomo` Proxy (optional)**: In-app blind import from ClashMeta / FlClash / local YAML; routes only Microsoft/OneDrive domains (including `svc.ms` and `spo-msedge.net` thumbnail CDNs), rejects everything else, and uses `routing-mark: 0x20000` to bypass other VPN apps with zero double-proxying.

---

## Requirements

### 1. Device Requirements

| Item | Requirement |
| --- | --- |
| ABI | `arm64-v8a` only |
| OS | Android 10+ (API 29+, `targetSdkVersion 35`), targeting Xiaomi HyperOS |
| Root | Magisk / KernelSU / APatch with `/data/adb/service.d/` support |
| Hook framework | Zygisk + LSPosed (Xposed API 82+) |

### 2. Verified System App Versions

Hooks match **exact DEX method signatures**, not OS version strings. Unmatched app builds fail safe with `PROFILE_MISMATCH` and attach zero hooks. See [docs/HYPEROS_PROFILES.md](docs/HYPEROS_PROFILES.md) to contribute new profiles.

| App | Package | Reference Version | Profile ID |
| --- | --- | --- | --- |
| Gallery | `com.miui.gallery` | `4.3.1.18` | `houji-gallery-4.3.1.18-v1` |
| Notes | `com.miui.notes` | `2.4.0.9` | `houji-notes-2.4.0.9-v1` |
| Sound Recorder | `com.android.soundrecorder` | `7.8.9.3` | `houji-recorder-7.8.9.3-v1` |
| Cloud Backup | `com.miui.cloudbackup` | `1.12.1.6.62.6` | `houji-cb-1.12.1.6.62.6-v2` |
| MiCloud Sync | `com.miui.micloudsync` | `1.12.0.2.10` | `houji-micloudsync-1.12.0.2.10-v1` |
| Cloud Service | `com.miui.cloudservice` | `1.12.0.10.50` | `houji-cloudservice-1.12.0.10.50-v1` |
| Frequent Phrases | `com.miui.phrase` | `5.7.8` | `houji-phrase-5.7.8-v1` |

These 7 packages are the only allowed scopes. Never enable `com.miui.passwords`, `com.xiaomi.finddevice`, or `com.xiaomi.account`.

### 3. Storage Backend (Pick One)

- **OneDrive via your own Azure App Registration (recommended)**:
  - Register a **public client** app in Microsoft Entra / Azure Portal matching your account type (`consumers` for personal accounts).
  - Enable **Allow public client flows** (required for Device Code login).
  - Add delegated permissions: **`Files.ReadWrite.All`** and **`offline_access`**.
  - Copy the **Application (client) ID** (**no client secret** needed).
  - Select region by **account ownership**, not physical location (`global` or `21vianet`).
- **OneDrive via personal `rclone` import**:
  - Supply the **same Client ID that issued the token**, matching tenant, and either the token JSON from `rclone authorize "onedrive"` or a single `[remote]` section (never paste the entire `rclone.conf`).
- **WebDAV**:
  - Server URL (HTTPS recommended), username, password/app password, and root path.

### 4. Optional: Standalone TUN-less Proxy

- Place an official `linux-arm64` `mihomo` binary at `/data/adb/m2od/proxy/mihomo` (`chmod 0755`).
- Provide your own Clash-compatible YAML profile or extract blindly from installed `ClashMetaForAndroid` / `FlClash`. See [docs/PROXY_SETUP.md](docs/PROXY_SETUP.md) (Chinese).

---

## Quick Start

1. **Install a full APK** containing `lib/arm64-v8a/libm2od_core.so`.
2. **Configure LSPosed scopes**: Enable the module and select **only** the 7 supported packages above.
3. **Start the core**: Open the app → **Settings** → toggle **核心服务** (grants root, deploys `/data/adb/m2od/`, installs `/data/adb/service.d/m2od-core.sh` autostart). Wait for the green running strip.
4. **Connect storage**: Tap **云端存储账号** and complete **OneDrive Device Code** sign-in (recommended) or enter **WebDAV** settings.
5. **Pick network mode**: Use the Home `[ Direct | DoH | Standalone Proxy ]` bar. If using the standalone proxy, import via **从其他代理软件导入** after placing `mihomo`.
6. **Refresh Gallery album switches (no PC required)**: In Settings, tap **刷新相册同步开关** (reads auto-backup albums via Android's read-only `SQLiteDatabase` through `app_process`, excluding private albums). Enable **OwnerEdits** only if you want in-app renames/moves/album edits mirrored to the ledger.
7. **Verify**: Run the in-app speed probe, reboot once to confirm autostart, and verify upload + restore on a few disposable files.

---

## Common Troubleshooting

See [docs/TROUBLESHOOTING.md](docs/TROUBLESHOOTING.md) (Chinese) for details.

- **Unmatched app version (`PROFILE_MISMATCH`)**: Safe zero-hook fallback; see [docs/HYPEROS_PROFILES.md](docs/HYPEROS_PROFILES.md).
- **Browser hits `/common/wrongplace`**: Microsoft personal account `nativeclient` quirk; switch to **Device Code** login.
- **Subscription pull `EOF` / `HTTP 403`**: Use in-app blind import or `scripts/inject-proxy.sh --file <yaml>`.
- **Proxy health / ledger check**: Run `/data/adb/service.d/m2od-proxy.sh health` (redacted status/timing only) or `/data/adb/m2od/bin/m2od-core verify-ledger --config /data/adb/m2od/m2od-core.json`.
- **Disable / rollback**: Disable LSPosed scopes, stop the core in Settings, and disable `/data/adb/service.d/m2od-core.sh` (and `m2od-proxy.sh` if present) before rebooting.

---

## Architecture & Layout

`m2od-core` listens strictly on `127.0.0.1:16888` with `X-MiCloud-Local-Key` auth. See [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md).

- `cmd/m2od-core/`: Daemon & CLI (`serve` / `probe` / `verify-ledger`)
- `internal/config/`, `internal/auth/`, `internal/cache/`: `0600` config, OAuth2 Device Code/PKCE/`rclone`, dual caches
- `internal/netdial/`: DoH racing, TLS probe, redacted `ProxyHealth`, multi-TCP transport
- `internal/provider/`: `StorageProvider`, `onedrive`, and `webdav`
- `internal/ledger/`, `internal/protocol/`: `WriteDelta` ledger, SHA-1 dedup, service contracts
- `internal/httpapi/`: Loopback router, redacted logging, `/local/admin/*`
- `android/`: Modular Miuix manager (`ManagerActivity`, `Home/Apps/SettingsTabView`, `ManagerSheets`), LSPosed hooks, `NativeAlbumsSync`/`Tool`, and `build.py`
- `scripts/`, `tools/`, `docs/`: Build, secret scan, proxy scripts, docs ([Setup](docs/OPEN_SOURCE_SETUP.md) · [Proxy](docs/PROXY_SETUP.md) · [Troubleshooting](docs/TROUBLESHOOTING.md) · [Architecture](docs/ARCHITECTURE.md) · [HyperOS Profiles](docs/HYPEROS_PROFILES.md))

---

## Build & Test

Requirements: Go `1.25`, Python `3`, JDK `21`, Android SDK Platform `35`, Build Tools `35.0.0`, NDK `28.2.13676358`, `xposed-api-82.jar`.

```sh
go vet ./...
go test -race ./...
sh scripts/secret-scan.sh
sh -n scripts/m2od-proxy.sh && bash -n scripts/inject-proxy.sh

# Build Go core BEFORE packaging the APK
sh scripts/build-core.sh
M2OD_XPOSED_API=/path/to/xposed-api-82.jar python3 android/build.py
# Or skip local signing:
# M2OD_XPOSED_API=/path/to/xposed-api-82.jar python3 android/build.py --unsigned

unzip -l android/build/micloud2onedrive-*.apk | grep 'lib/arm64-v8a/libm2od_core.so'
```

CI (`java-unit-tests`) also runs 7 standalone pure-JDK (`--release 8`) unit tests. Reuse an existing local keystore via `M2OD_SIGNING_DIR` (never commit keystores).

---

## Roadmap

- [x] Single-APK consolidation (UI + LSPosed + pure-Go `m2od-core`)
- [x] Built-in Microsoft Device Code login and WebDAV backend
- [x] SHA-1 instant dedup, `WriteDelta` fast path, mobile memory caps, log rotation
- [x] Standalone TUN-less `mihomo` proxy (`routing-mark: 0x20000`, thumbnail CDN rules, blind importer, redacted health probe)
- [x] Hot-toggleable `OwnerEdits` (metadata-only ledger updates)
- [x] Zero-PC on-device `gallery-native-albums.json` refresh (`app_process` + read-only `SQLiteDatabase`)
- [x] Control center UI & modularized `ManagerActivity` (cold-start retry + self-healing banners)
- [ ] First `v0.9.2-alpha` GitHub Release and redacted UI screenshots
- [ ] Live regression matrix for Recorder, Notes, and real WebDAV servers
- [ ] Additional HyperOS / device version profiles (community PRs welcome)
- [ ] `S3` `StorageProvider` and chunked uploads for non-Gallery large files

---

## Disclaimer, Privacy & License

- Personal research & self-hosted backup tool; unaffiliated with Xiaomi or Microsoft.
- Never include subscription URLs, node configs, tokens, Client IDs, passwords, keystores, emails, serials, raw logs, or private album names in Issues or PRs.
- [MIT License](LICENSE) · [NOTICE](NOTICE) · [SECURITY.md](SECURITY.md) · [CONTRIBUTING.md](CONTRIBUTING.md).
