# Contributing to m2od

Start with the [architecture](docs/ARCHITECTURE.md) and
[setup guide](docs/OPEN_SOURCE_SETUP.md). Keep changes focused; include a
regression test for behavior changes and call out any migration or rollback
requirements.

## Code layout

| Path | Responsibility |
| --- | --- |
| `cmd/m2od-core`, `internal/httpapi` | Core entry point and authenticated loopback routing |
| `internal/config`, `internal/auth`, `internal/netdial` | Private configuration, OAuth and network transport |
| `internal/provider`, `internal/provider/onedrive` | Storage interface and OneDrive implementation |
| `internal/ledger`, `internal/protocol` | Backup state, journals and service-specific contracts |
| `android/` | Manager UI, service deployment, LSPosed adapter and APK assembly |
| `scripts/`, `tools/` | Build and release checks; separate migration utilities |

For app-version changes, follow [HyperOS profiles](docs/HYPEROS_PROFILES.md).

## Checks and build

Run from the repository root. Use Go 1.25 with a race-enabled host toolchain
and format changed Go files with `gofmt`. Use local fake OAuth/Graph servers
and synthetic fixtures, not live accounts.

```sh
go test -race ./...
sh scripts/secret-scan.sh
```

For a complete arm64 APK, build the Go core **before** packaging:

```sh
sh scripts/build-core.sh
python3 android/build.py
unzip -l android/build/micloud2onedrive-*.apk | grep 'lib/arm64-v8a/libm2od_core.so'
```

The Android build uses Python 3, JDK 21, Android SDK platform 35, Build Tools
35.0.0, NDK 28.2.13676358 and Xposed API 82. Set `JAVA_HOME`,
`ANDROID_SDK_ROOT`, `ANDROID_NDK_HOME` and `M2OD_XPOSED_API` (or place
`xposed-api-82.jar` at `android/libs/xposed-api-82.jar`). Do not commit
machine-specific paths.
Development snapshots may lack the core entry point. If the core build
fails or the library is missing, do not distribute the APK as a working
backup service. The packager can omit the library.

## Security and privacy

- Never hardcode Client IDs, tokens, passwords, local keys or signing material.
  Keep private state out of Git, including `rclone.conf`, OAuth callbacks,
  device exports and `android/.signing/`. Use the private file helpers for
  sensitive state (owner-only `0600`, atomic replacement).
- Keep the listener on loopback, authenticate local requests and preserve TLS
  hostname and certificate verification. Never widen scope to
  `com.miui.passwords`, `com.xiaomi.finddevice` or `com.xiaomi.account`.
- Do not include personal data in code, fixtures, issue reports or PRs.
  Share synthetic examples and redacted results only. Omit raw logs, headers,
  signed URLs, account and device IDs, and private filenames.
- Review the staged diff and all new files manually. The scanner uses
  `git grep`; it skips untracked files, `docs/`, `README.md`, `NOTICE` and
  itself. A passing scan is not a complete review.

In your PR, explain the behavior change, list checks run and results, and
distinguish host tests from device testing. Note anything not verified.
