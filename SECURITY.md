# Security Policy

## Hard Exclusions

MiCloud2OneDrive **never** hooks, scopes, schedules, proxies, or touches:
- `com.miui.passwords`
- `com.xiaomi.finddevice`
- `com.xiaomi.account`

PRs or builds that weaken these exclusions will be rejected.

## Credential & Data Boundaries

- No third-party OAuth Client ID, client secret, bearer token, refresh token, local key, or signing keystore is ever committed or embedded.
- Local daemon traffic binds strictly to loopback (`127.0.0.1:16888`) and requires `X-MiCloud-Local-Key`.
- Sensitive state files are written with owner-only `0600` permissions via atomic replacement and `O_NOFOLLOW`.
- TLS SNI and full certificate verification are always preserved in `internal/netdial`, including DoH and candidate-IP racing.

## Reporting a Vulnerability

Please do **not** open a public issue containing credentials, tokens, OAuth callbacks, raw logs, private paths, device/account identifiers, or personal filenames.

Instead, open a GitHub Security Advisory (private vulnerability report) on the repository, or describe the issue minimally using synthetic reproduction steps.
