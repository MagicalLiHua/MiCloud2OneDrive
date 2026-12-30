#!/usr/bin/env bash
# Safely inject a private Clash/mihomo subscription URL (including clash:// or
# clashmeta:// deep links) OR an exported local YAML profile into the device's
# standalone TUN-less proxy (/data/adb/m2od/proxy/), without echoing secrets,
# writing them to shell history, or committing anything to Git.
#
# Usage:
#   sh scripts/inject-proxy.sh                 # prompt hidden subscription URL
#   sh scripts/inject-proxy.sh --file <yaml>   # import proxies from exported YAML
#   sh scripts/inject-proxy.sh --no-switch     # do not update m2od-core proxyUrl

set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
TEMPLATE="$ROOT/scripts/proxy-config.template.yaml"
ADB="${ADB:-}"
if [ -z "$ADB" ]; then
  if command -v adb >/dev/null 2>&1; then
    ADB="$(command -v adb)"
  elif [ -x "$HOME/Library/Android/sdk/platform-tools/adb" ]; then
    ADB="$HOME/Library/Android/sdk/platform-tools/adb"
  else
    echo "adb not found; set ADB=/path/to/adb" >&2
    exit 1
  fi
fi

SRC_FILE=""
SWITCH_CORE=1
while [ $# -gt 0 ]; do
  case "$1" in
    --file)
      [ $# -ge 2 ] || { echo "missing path after --file" >&2; exit 2; }
      SRC_FILE="$2"
      shift 2
      ;;
    --no-switch)
      SWITCH_CORE=0
      shift
      ;;
    -h|--help)
      sed -n '2,10p' "$0"
      exit 0
      ;;
    *)
      echo "unknown argument: $1" >&2
      exit 2
      ;;
  esac
done

TMPDIR_LOCAL="$(mktemp -d)"
chmod 0700 "$TMPDIR_LOCAL"
cleanup() {
  rm -rf "$TMPDIR_LOCAL"
  "$ADB" shell 'su -c "rm -f /data/local/tmp/m2od_cfg.tmp /data/local/tmp/m2od_prov.tmp"' >/dev/null 2>&1 || true
}
trap cleanup EXIT

"$ADB" get-state >/dev/null

if [ -n "$SRC_FILE" ]; then
  [ -f "$SRC_FILE" ] || { echo "file not found: $SRC_FILE" >&2; exit 1; }
  python3 - "$TEMPLATE" "$SRC_FILE" "$TMPDIR_LOCAL/config.yaml" "$TMPDIR_LOCAL/onedrive.yaml" <<'PY'
import sys, re
tpl_path, src_path, cfg_out, prov_out = sys.argv[1:5]
with open(src_path, "r", encoding="utf-8") as f:
    src = f.read()

# Extract only the top-level proxies: block without echoing any content.
lines = src.splitlines(keepends=True)
start = None
end = len(lines)
for i, line in enumerate(lines):
    if re.match(r"^proxies:\s*(#.*)?$", line):
        start = i
        continue
    if start is not None and i > start and re.match(r"^[A-Za-z0-9_-]+:\s*", line):
        end = i
        break
if start is None:
    sys.stderr.write("error: exported YAML has no top-level 'proxies:' section\n")
    sys.exit(1)

proxies_block = "".join(lines[start:end]).rstrip() + "\n"
with open(prov_out, "w", encoding="utf-8") as f:
    f.write(proxies_block)

with open(tpl_path, "r", encoding="utf-8") as f:
    tpl = f.read()

new_provider = """proxy-providers:
  onedrive-sub:
    type: file
    path: ./providers/onedrive.yaml
    exclude-filter:"""
tpl_new, count = re.subn(
    r"proxy-providers:\n  onedrive-sub:\n    type: http\n    url: \"YOUR_SUBSCRIPTION_URL_HERE\"\n    interval: 86400\n    path: \./providers/onedrive\.yaml\n    exclude-filter:",
    new_provider,
    tpl,
    count=1,
)
if count != 1:
    sys.stderr.write("error: template format mismatch\n")
    sys.exit(1)
with open(cfg_out, "w", encoding="utf-8") as f:
    f.write(tpl_new)
print("Prepared file-mode config (secrets not displayed).")
PY
  chmod 0600 "$TMPDIR_LOCAL/config.yaml" "$TMPDIR_LOCAL/onedrive.yaml"
  "$ADB" push "$TMPDIR_LOCAL/onedrive.yaml" /data/local/tmp/m2od_prov.tmp >/dev/null
  "$ADB" push "$TMPDIR_LOCAL/config.yaml" /data/local/tmp/m2od_cfg.tmp >/dev/null
  "$ADB" shell 'su -c "
set -e
mkdir -p /data/adb/m2od/proxy/providers
chmod 0700 /data/adb/m2od/proxy /data/adb/m2od/proxy/providers
mv /data/local/tmp/m2od_prov.tmp /data/adb/m2od/proxy/providers/onedrive.yaml
chown root:root /data/adb/m2od/proxy/providers/onedrive.yaml
chmod 0600 /data/adb/m2od/proxy/providers/onedrive.yaml
mv /data/local/tmp/m2od_cfg.tmp /data/adb/m2od/proxy/config.yaml
chown root:root /data/adb/m2od/proxy/config.yaml
chmod 0600 /data/adb/m2od/proxy/config.yaml
"'
else
  printf "Paste subscription URL (or clash:// link; input hidden): "
  IFS= read -rs RAW_INPUT
  printf "\n"
  if [ -z "$RAW_INPUT" ]; then
    echo "empty input; aborted" >&2
    exit 1
  fi
  RAW_INPUT="$RAW_INPUT" python3 - "$TEMPLATE" "$TMPDIR_LOCAL/config.yaml" <<'PY'
import json, os, sys, urllib.parse
tpl_path, cfg_out = sys.argv[1:3]
raw = os.environ["RAW_INPUT"].strip()
u = urllib.parse.urlparse(raw)
if u.scheme.lower() in ("clash", "clashmeta", "mihomo", "flclash"):
    qs = urllib.parse.parse_qs(u.query, keep_blank_values=False)
    vals = qs.get("url")
    if not vals:
        sys.stderr.write("error: deep link has no url= parameter\n")
        sys.exit(1)
    raw = vals[0].strip()
    u = urllib.parse.urlparse(raw)

if u.scheme.lower() not in ("http", "https") or not u.hostname:
    sys.stderr.write("error: extracted URL is not valid http/https\n")
    sys.exit(1)

with open(tpl_path, "r", encoding="utf-8") as f:
    tpl = f.read()

placeholder = '"YOUR_SUBSCRIPTION_URL_HERE"'
if tpl.count(placeholder) != 1:
    sys.stderr.write("error: template placeholder missing\n")
    sys.exit(1)

# JSON double-quoted string is valid YAML scalar and safely escapes quotes/backslashes.
cfg = tpl.replace(placeholder, json.dumps(raw, ensure_ascii=False))
with open(cfg_out, "w", encoding="utf-8") as f:
    f.write(cfg)
print(f"Prepared http-provider config for scheme={u.scheme.lower()} (URL not displayed).")
PY
  unset RAW_INPUT
  chmod 0600 "$TMPDIR_LOCAL/config.yaml"
  "$ADB" push "$TMPDIR_LOCAL/config.yaml" /data/local/tmp/m2od_cfg.tmp >/dev/null
  "$ADB" shell 'su -c "
set -e
mkdir -p /data/adb/m2od/proxy/providers
chmod 0700 /data/adb/m2od/proxy /data/adb/m2od/proxy/providers
mv /data/local/tmp/m2od_cfg.tmp /data/adb/m2od/proxy/config.yaml
chown root:root /data/adb/m2od/proxy/config.yaml
chmod 0600 /data/adb/m2od/proxy/config.yaml
"'
fi

echo "Restarting standalone mihomo proxy..."
"$ADB" shell 'su -c "/data/adb/service.d/m2od-proxy.sh restart"'

if [ "$SWITCH_CORE" -eq 1 ]; then
  echo "Switching m2od-core netdial.proxyUrl to http://127.0.0.1:17890..."
  "$ADB" shell 'su -c "
KEY=\$(cat /data/adb/m2od/local.key)
ADDR=\$(grep -oE \"127\\.0\\.0\\.1:[0-9]+\" /data/adb/m2od/m2od-core.json | head -n 1)
curl -sS -m 10 -X POST -H \"X-MiCloud-Local-Key: \$KEY\" -H \"Content-Type: application/json\" -d \"{\\\"chunkBytes\\\":5242880,\\\"downloadConcurrency\\\":8,\\\"dohPreset\\\":\\\"system\\\",\\\"proxyUrl\\\":\\\"http://127.0.0.1:17890\\\"}\" \"http://\$ADDR/local/admin/netdial\"; echo
sleep 2
curl -sS -m 20 -X POST -H \"X-MiCloud-Local-Key: \$KEY\" -H \"Content-Type: application/json\" -d \"{}\" \"http://\$ADDR/local/admin/netprobe\"; echo
"' | python3 -c '
import sys, json
for line in sys.stdin:
    line = line.strip()
    if not line.startswith("{"):
        continue
    j = json.loads(line)
    d = j.get("data", {})
    if "results" in d:
        for r in d["results"]:
            print("NETPROBE:", r.get("host"), "ok=", r.get("ok"), "ms=", r.get("connectMs"), "err=", r.get("errorCode"))
    else:
        print("NETDIAL:", {k: d.get(k) for k in ("hasProxy", "dohPreset", "chunkBytes", "downloadConcurrency")})
'
fi
echo "Done."
