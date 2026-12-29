# Architecture

`m2od` consolidates four legacy layers into one signed APK containing:
1. **Android UI & Service Manager** (`android/`): Rain/Miuix-style dashboard, OneDrive OAuth setup (user Azure Client ID PKCE or `rclone` token import), network probe (`netprobe`), `service.d` deployer, and redacted diagnostic exporter.
2. **LSPosed Thin Adapter** (`android/`): Version-profiled hooks redirecting Xiaomi Cloud routes to `http://127.0.0.1:16888` with a single `X-MiCloud-Local-Key`. Hard-excludes `com.miui.passwords`, `com.xiaomi.finddevice`, and `com.xiaomi.account`.
3. **Pure-Go Core Binary (`m2od-core`)**:
   - `internal/config`: Strict `0600` `O_NOFOLLOW` JSON loader and regional endpoint profiles (`global`, `21vianet`).
   - `internal/auth`: Unified local key + OAuth2 PKCE + `rclone` token/`rclone.conf` import and single-flight auto-refresh (zero hardcoded Client IDs).
   - `internal/netdial`: Direct-connection optimizer (DoH + candidate-IP TLS latency probe with strict SNI & cert verification, HTTP/2 pooling, `320 KiB`-aligned chunk recommendations, optional proxy, system-DNS fallback).
   - `internal/provider` & `internal/provider/onedrive`: Backend-neutral `StorageProvider` interface + pure-Go OneDrive Personal implementation (`upload-session-safe`, omitted `item.name`, 0-byte placeholder pinning, `QuickXorHash`, full-byte readback verification).
   - `internal/ledger`: Wire-compatible `m2od-gallery-delta-v1` codec, content-addressed `BlobEngine`, `FileStage`, `StreamJournal`, and `SteadyIntent`.
   - `internal/protocol/*`: `status`, `sfs`, `notes`, `micloudsync`, `pdc`, `appbackup`, and `gallery`.
   - `internal/httpapi`: Single loopback HTTP router with template-only redacted request logging and admin endpoints (`/local/admin/*`).
   - `cmd/m2od-core`: Daemon entry point and offline CLI helpers.

Historical one-shot migration scripts live separately under `tools/`.
