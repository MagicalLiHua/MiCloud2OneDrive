# Set up MiCloud2OneDrive

**Development status:** `0.8.4-alpha` has been validated on HyperOS 4 /
Android 17 (including pure-Go `m2od-core`, domestic DoH optimization and
multi-TCP parallel `Range` downloads). Keep your existing backup until you
have verified a restore on your own device.

One signed APK contains the manager, the LSPosed adapter and the arm64 Go
service (`m2od-core`). You need a rooted arm64 device with LSPosed and
`service.d` support, **not Termux or a legacy backup app**. The adapter talks
to the core on authenticated loopback (`127.0.0.1:16888`).

**Never scope, hook, schedule or proxy** `com.miui.passwords`,
`com.xiaomi.finddevice` or `com.xiaomi.account`. These are hard exclusions.

## Before connecting

1. Upgrading from `micloudd` + `cloudpierd`? Follow the [cutover checklist](#cutover-and-rollback)
   first. Otherwise, start with LSPosed scopes disabled.
2. Install a trusted full APK. For local builds, follow the [build checks](../CONTRIBUTING.md#checks-and-build)
   and verify it contains `lib/arm64-v8a/libm2od_core.so`.
3. In settings, select **部署并启动 m2od-core** (deploy and start). This requires
   root and enables boot startup. Confirm that the local admin service responds
   in **直连网络测速（netprobe）**. A start request alone is not a health check.
   If the core, configuration or admin routes are missing, stop here.
4. Open **连接 OneDrive** and choose **one** method below. Use `global` for a
   global account and `21vianet` only for a tenant in that cloud. Choose by
   account, not by your physical location.

## A. Your Azure application (OAuth2 PKCE)

1. Register a public client for your account type. Use the exact redirect URI
   requested by your build (`redirect_uri` in the authorization request).
   Review the requested delegated scopes: `Files.ReadWrite.All offline_access`.
   The app needs the Application (client) ID, **not a client secret**.
2. Select **Azure PKCE**, enter your Client ID, tenant (`consumers` for
   personal accounts) and region. Request the link and open it in the browser.
3. Sign in, review consent and return to the same dialog. Prefer pasting the
   full callback URL so the app can check the redirect and state. The dialog
   also accepts the authorization code. Finish authorization. If the session
   has expired, start again; never share the link, callback or code.

> **Note on browser redirect (`nativeclient`):** On some Microsoft personal
> accounts, `redirect_uri=https://login.microsoftonline.com/common/oauth2/nativeclient`
> redirects browsers to `/common/wrongplace` and hides the code. In that case,
> use the **OAuth2 Device Code flow** (`POST /consumers/oauth2/v2.0/devicecode`
> → visit `https://www.microsoft.com/link`) with your own public Client ID and
> store the resulting credential only in `/data/adb/m2od/oauth.json` (`0600`).
> Built-in Device Code UI is on the roadmap.

## B. Your own rclone authorization

Select **导入 rclone 授权**. Enter the **same Client ID that issued the token**
and the matching tenant. The UI requires the ID even if the section contains it.
Paste only one of these:

- The token JSON object from your own `rclone authorize "onedrive"` flow,
  without the surrounding terminal instructions.
- One plaintext `rclone.conf` section, starting with its `[remote]` header,
  containing `type = onedrive` and a single-line `token = ...`. Keep matching
  `client_id`, `tenant`, `drive_id` and `drive_type` if present. Omit secrets
  other than the token and never paste the entire file.

Import, then clear any clipboard copies. For unattended operation, use a
refreshable authorization. If the original client is unknown or incompatible,
authorize again with your own app rather than substituting an unrelated ID.
m2od embeds **no third-party Client ID**. rclone is MIT-licensed; see the
[third-party notice](../NOTICE).

## Direct connections from China

In **直连网络测速（netprobe）**, tap **一键优选并应用（DoH + 加速节点）**
(`POST /local/admin/netprobe/optimize`) to race your system DNS against the
built-in domestic HTTPS DNS-JSON presets (`alidns`:
`https://dns.alidns.com/resolve`, `dnspod`: `https://doh.pub/dns-query`) or a
custom HTTPS DoH resolver, then apply the fastest verified TLS IPs and
recommended upload chunk size live without restarting `m2od-core`.

| Setting in `netDial` | What to try |
| --- | --- |
| `dohUrl` | Built-in presets (`alidns`, `dnspod`) or a trusted HTTPS DNS-JSON resolver without embedded credentials. Leave blank to use system DNS. |
| `candidateIps` | Automatically populated by `netprobe/optimize` (or configured manually per exact hostname). Stale entries clear when changing DoH/proxy. |
| `chunkBytes` | Positive multiple of 320 KiB (327680 bytes), at most 10 MiB (`1.25 / 2.5 / 5 / 10 MiB` presets in the UI). |
| `downloadConcurrency` | `1–8` (default `4`). Files `>= 4 MiB` download via independent multi-TCP HTTP/1.1 `Range` connections (memory bounded to `<= concurrency × 2 MiB`). |
| `proxyUrl` | Optional HTTP, HTTPS, SOCKS5 or SOCKS5H proxy. Leave blank for direct transport. |

For direct TLS, [internal/netdial](../internal/netdial/netdial.go) races
candidates with the **original hostname as SNI and full certificate
verification**, falling back to system DNS. Do not replace hostnames with IPs.
Control-plane `graph.microsoft.com` requests keep HTTP/2 multiplexing, while
pre-signed large transfers use multi-TCP HTTP/1.1 (`TransportH1`) to bypass
per-connection throughput limits.

## Cutover and rollback

- [ ] Pause sync and drain pending writes. Save a private, restorable copy of
      the legacy configuration, keys, ledger, queues, boot settings and module
      scopes. Keep an independent copy of the original files.
- [ ] Disable the old module and both legacy autostarts. Stop `micloudd` and
      `cloudpierd`, restart affected apps and confirm the listener is free.
      **Never run both stacks against the same backup.**
- [ ] Follow setup above with separate m2od state. Keep Gallery off and changes
      disabled. Check authorization and the destination before enabling one
      [supported scope](HYPEROS_PROFILES.md) at a time. Use a disposable item
      in an isolated test destination, restore it and compare bytes. Check
      again after reboot before resuming normal sync.
- [ ] **Rollback on mismatch:** pause sync, disable m2od scopes and stop the
      core. **Stop does not disable startup.** Disable
      `/data/adb/service.d/m2od-core.sh` before rebooting. Preserve m2od state
      separately, reconcile any new writes and confirm the core is down.
      Restore the saved legacy state, scopes and startup settings, then verify
      a restore before resuming writes.
