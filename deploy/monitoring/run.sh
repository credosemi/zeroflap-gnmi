#!/usr/bin/env bash
# Bring up the ZeroFlap module telemetry visualization stack:
#
#   zf-gnmi --gNMI--> Telegraf --/metrics--> Prometheus --> Grafana
#
# It collects from the switches listed in switches.conf (copy
# switches.conf.example to start). With no switches.conf it runs a simulated
# zf-gnmi server instead, so the whole pipeline shows data with no hardware.
#
# Usage:
#   ./run.sh up             start the stack against the switches in switches.conf,
#                           or a simulated gNMI server if none are listed
#   ./run.sh up --sim       run the simulator this time, ignoring switches.conf
#   ./run.sh up --no-sim    start the stack without the simulator, even with no switches listed
#   ./run.sh down [-v]      stop the stack (-v also removes volumes)
#   ./run.sh logs [service] follow logs (logs telegraf shows which switches it subscribed to)
#   ./run.sh ps             show service status
#   ./run.sh zfctl <args>   run zfctl in a container, no local build needed:
#                             ./run.sh zfctl state                       (the simulator)
#                             ./run.sh zfctl --addr 10.0.0.11:9339 state  (a switch)
#                           File arguments (--tls-ca, firmware images) must be under
#                           the directory you run it from.
set -euo pipefail
# zfctl runs in the caller's directory, so relative file arguments still work
# after the cd below. pwd -W gives Git Bash on Windows a path Docker accepts.
CALLER_DIR="$(pwd -W 2>/dev/null || pwd)"
cd "$(dirname "$0")"

SWITCHES=switches.conf

# True when switches.conf lists at least one switch.
has_switches() {
  [ -f "$SWITCHES" ] && tr -d '\r' < "$SWITCHES" | sed 's/#.*//' | grep -q '[^[:space:]]'
}

print_urls() {
  cat <<EOF

Credo telemetry stack is up:
  Grafana     http://localhost:${GRAFANA_PORT:-3009}   (log in as admin to edit; password admin unless GRAFANA_ADMIN_PASSWORD is set)
                dashboards: PILOT - Prometheus / "1 - Datacenter" (start here)
  Prometheus  http://localhost:${PROMETHEUS_PORT:-9090}
  Telegraf    http://localhost:${TELEGRAF_PORT:-9273}/metrics

  Override host ports with GRAFANA_PORT / PROMETHEUS_PORT / TELEGRAF_PORT / GNMI_PORT,
  and the interface they bind to with the matching *_BIND (default 127.0.0.1).
EOF
}

up() {
  local mode=""
  while [ $# -gt 0 ]; do
    case "$1" in
      --sim)   mode=sim; shift ;;
      --no-sim) mode=no-sim; shift ;;
      *) echo "unknown option: $1" >&2; exit 2 ;;
    esac
  done

  if [ "$mode" = sim ] || { [ -z "$mode" ] && ! has_switches; }; then
    echo ">> starting stack with a simulated zf-gnmi server"
    ZF_GNMI_SIM=true COMPOSE_PROFILES=sim docker compose up -d --build
    # Telegraf reads switches.conf only at start, and compose doesn't recreate
    # it when the file changes.
    ZF_GNMI_SIM=true docker compose restart telegraf >/dev/null
    print_urls
    echo "  gNMI (sim)  localhost:${GNMI_PORT:-9339}"
    return
  fi

  if has_switches; then
    echo ">> starting stack against the switches in $SWITCHES"
  else
    echo ">> starting stack without the simulator; no switches in $SWITCHES, so expecting gNMI at zf-gnmi:9339"
  fi
  ZF_GNMI_SIM=false docker compose up -d --build telegraf prometheus grafana grafana-folders
  ZF_GNMI_SIM=false docker compose restart telegraf >/dev/null
  print_urls
  echo "  (./run.sh logs telegraf shows which switches it subscribed to)"
}

# zfctl runs the zfctl in the stack's image, building the image first if needed.
# It joins the stack's network, so the simulator is reachable as zf-gnmi:9339
# (the default address here).
zfctl() {
  docker compose --progress quiet --profile zfctl build zfctl
  local tty=()
  [ -t 0 ] && [ -t 1 ] || tty=(-T) # no TTY when piped, so --json output stays clean
  ZFCTL_WORKDIR="$CALLER_DIR" docker compose --progress quiet --profile zfctl run --rm ${tty[@]+"${tty[@]}"} zfctl "$@"
}

case "${1:-up}" in
  up)   shift || true; up "$@" ;;
  zfctl) shift; zfctl "$@" ;;
  down) shift; docker compose --profile sim down "$@" ;;
  logs) shift; docker compose --profile sim logs -f "$@" ;;
  ps)   docker compose --profile sim ps ;;
  -h|--help|help)
    sed -n '2,/^set -euo/{/^set -euo/d;s/^# \{0,1\}//;p}' "$0" ;;
  *) echo "usage: $0 {up [--sim | --no-sim] | down [-v] | logs [svc] | ps | zfctl <args>}" >&2; exit 2 ;;
esac
