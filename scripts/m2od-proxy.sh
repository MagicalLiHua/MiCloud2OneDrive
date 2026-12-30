#!/system/bin/sh
# Standalone TUN-less loopback proxy runner for MiCloud2OneDrive (m2od-core).
# Does NOT occupy Android's VpnService/TUN slot, so other VPN/proxy apps can
# be toggled freely. Keep secrets/subscriptions strictly in config.yaml (0600).
#
# Usage: m2od-proxy.sh [start|stop|restart|status|health]   (default: start after boot)

DIR=/data/adb/m2od/proxy
BIN="$DIR/mihomo"
CFG="$DIR/config.yaml"
LOG="$DIR/mihomo.log"
PIDFILE="$DIR/mihomo.pid"
DISABLED="$DIR/service.disabled"

is_running() {
  [ -f "$PIDFILE" ] || return 1
  pid=$(cat "$PIDFILE" 2>/dev/null)
  [ -n "$pid" ] && kill -0 "$pid" 2>/dev/null || return 1
  grep -qa "mihomo" "/proc/$pid/cmdline" 2>/dev/null || return 1
  return 0
}

provider_ok() {
  [ -f "$CFG" ] || return 1
  if grep -qE '^[[:space:]]*type:[[:space:]]*file[[:space:]]*$' "$CFG" 2>/dev/null; then
    [ -s "$DIR/providers/onedrive.yaml" ] || return 1
    grep -qE '^[[:space:]]*-[[:space:]]' "$DIR/providers/onedrive.yaml" 2>/dev/null || return 1
  else
    grep -qE '^[[:space:]]*proxies:[[:space:]]*$' "$CFG" 2>/dev/null || return 1
  fi
  return 0
}

listen_ok() {
  if command -v nc >/dev/null 2>&1 && nc -z -w 1 127.0.0.1 17890 >/dev/null 2>&1; then
    return 0
  fi
  grep -Eq '^[ ]*[0-9]+: (0000000000000000FFFF0000)?0100007F:45E2 +[^ ]+ +0A ' /proc/net/tcp /proc/net/tcp6 2>/dev/null
}

print_state() {
  if is_running; then
    echo "running:$(cat "$PIDFILE" 2>/dev/null)"
  else
    echo "stopped"
  fi
  if provider_ok; then echo "provider_ok:1"; else echo "provider_ok:0"; fi
  if listen_ok; then echo "listen:1"; else echo "listen:0"; fi
}

stop_svc() {
  if is_running; then
    pid=$(cat "$PIDFILE" 2>/dev/null)
    kill "$pid" 2>/dev/null || true
    i=0
    while [ "$i" -lt 10 ] && kill -0 "$pid" 2>/dev/null; do
      sleep 0.3
      i=$((i + 1))
    done
    kill -9 "$pid" 2>/dev/null || true
  fi
  rm -f "$PIDFILE"
}

start_svc() {
  [ ! -e "$DISABLED" ] || exit 0
  [ -x "$BIN" ] || { echo "missing executable: $BIN" >&2; exit 1; }
  [ -f "$CFG" ] || { echo "missing config: $CFG" >&2; exit 1; }
  if grep -q "YOUR_SUBSCRIPTION_URL_HERE" "$CFG" 2>/dev/null; then
    echo "config.yaml still contains placeholder subscription URL" >&2
    exit 0
  fi
  if grep -qE '^[[:space:]]*type:[[:space:]]*file[[:space:]]*$' "$CFG" 2>/dev/null; then
    PROV="$DIR/providers/onedrive.yaml"
    if [ ! -s "$PROV" ] || ! grep -qE '^[[:space:]]*-[[:space:]]' "$PROV" 2>/dev/null; then
      echo "provider file missing or empty: $PROV (refusing to start with silent direct fallback)" >&2
      exit 1
    fi
    chmod 0600 "$PROV" 2>/dev/null || true
  fi
  chmod 0700 "$DIR" 2>/dev/null || true
  chmod 0600 "$CFG" 2>/dev/null || true
  if is_running; then
    echo "already running (pid=$(cat "$PIDFILE"))"
    exit 0
  fi
  nohup "$BIN" -d "$DIR" -f "$CFG" > "$LOG" 2>&1 </dev/null &
  pid=$!
  echo "$pid" > "$PIDFILE"
  chmod 0600 "$PIDFILE" "$LOG" 2>/dev/null || true
  sleep 1
  if is_running; then
    echo "started (pid=$pid)"
  else
    rm -f "$PIDFILE"
    echo "failed to start; inspect $LOG" >&2
    exit 1
  fi
}

case "${1:-boot}" in
  boot)
    while [ "$(getprop sys.boot_completed)" != "1" ]; do sleep 2; done
    sleep 5
    start_svc
    ;;
  start)
    start_svc
    ;;
  stop)
    stop_svc
    echo "stopped"
    ;;
  restart)
    stop_svc
    sleep 0.5
    start_svc
    ;;
  status)
    print_state
    is_running || exit 1
    ;;
  health)
    print_state
    if command -v curl >/dev/null 2>&1 && listen_ok && provider_ok; then
      probe=$(curl -x http://127.0.0.1:17890 -sS -o /dev/null -w '%{http_code} %{time_total}' --max-time 8 https://login.microsoftonline.com/common/v2.0/.well-known/openid-configuration 2>/dev/null)
      set -- $probe
      echo "http_code:${1:-000}"
      echo "elapsed:${2:-0}"
    fi
    ;;
  *)
    echo "usage: $0 [boot|start|stop|restart|status|health]" >&2
    exit 2
    ;;
esac
