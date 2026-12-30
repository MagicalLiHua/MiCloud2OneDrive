#!/system/bin/sh
# Standalone TUN-less loopback proxy runner for MiCloud2OneDrive (m2od-core).
# Does NOT occupy Android's VpnService/TUN slot, so other VPN/proxy apps can
# be toggled freely. Keep secrets/subscriptions strictly in config.yaml (0600).
#
# Usage: m2od-proxy.sh [start|stop|restart|status]   (default: start after boot)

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
    if is_running; then
      echo "running (pid=$(cat "$PIDFILE"))"
    else
      echo "stopped"
      exit 1
    fi
    ;;
  *)
    echo "usage: $0 [boot|start|stop|restart|status]" >&2
    exit 2
    ;;
esac
