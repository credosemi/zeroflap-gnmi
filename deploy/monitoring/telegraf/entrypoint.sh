#!/bin/sh
# Telegraf entrypoint: turn switches.conf into Telegraf config, then start
# Telegraf with it.
#
# For each switch it writes one [[inputs.gnmi]] (from gnmi-input.conf.tmpl)
# and, for a named switch, a processors.enum entry renaming its `source` label
# from the host the input dialed to the switch's name. The gNMI input sets
# `source` itself and an input's own [inputs.gnmi.tags] can't override it, so
# the rename has to be a processor.
#
# With ZF_GNMI_SIM=true (run.sh --sim), no switches.conf, or no switches in
# it, Telegraf subscribes to the in-stack simulator instead.
set -euf
DIR=/etc/credo-monitoring
LIST=$DIR/switches.conf
TEMPLATE=$DIR/telegraf/gnmi-input.conf.tmpl
OUT=/tmp/credo-telegraf.d
GEN=$OUT/switches.conf

mkdir -p "$OUT"
: > "$GEN"
n=0

die() {
  echo "credo: switches.conf line $n: $*" >&2
  exit 1
}

# input LINES: append one [[inputs.gnmi]] to GEN, with LINES in place of @SWITCH@.
input() {
  SWITCH="$1" awk '
    /^\[\[inputs\.gnmi\]\]/ { on = 1 }
    !on { next }
    /@SWITCH@/ { print ENVIRON["SWITCH"]; next }
    { print }' < "$TEMPLATE" | tr -d '\r' >> "$GEN"
}

# read_switches: one input per switch line, collecting the name mapping. A
# function, so the `set --` that splits each line leaves the script's own
# arguments (the Telegraf command) alone.
read_switches() {
  while IFS= read -r line || [ -n "$line" ]; do
    n=$((n + 1))
    line=$(printf '%s' "$line" | tr -d '\r' | sed 's/#.*//')
    # Unquoted on purpose, to split the fields (set -f stops globbing).
    # shellcheck disable=SC2086
    set -- $line
    [ $# -eq 0 ] && continue
    case $line in *[\"\\]*) die "quotes and backslashes aren't allowed" ;; esac
    [ $# -ge 2 ] || die "expected: name host:port [tls] [skip-verify] [ca=FILE] [server-name=NAME]"
    name=$1 addr=$2
    shift 2

    port=${addr##*:}
    host=${addr%:*}
    case $addr in *:*) ;; *) die "'$addr' needs a port, e.g. $addr:9339" ;; esac
    case $port in '' | *[!0-9]*) die "'$addr' has no valid port" ;; esac
    host=${host#\[}
    host=${host%\]}
    # The dashboards tell switches apart by `source`, the host alone, so two
    # servers on one host (SSH tunnels on different ports, say) would merge.
    case $seen in *" $host "*) die "host $host is already listed; each host can appear once" ;; esac
    seen="$seen$host "

    # The options mirror zfctl's TLS flags (--tls, --tls-skip-verify,
    # --tls-ca, --tls-server-name), and like them, any of them turns TLS on.
    # tls alone verifies against the container's system CAs.
    tls=""
    on=""
    for opt; do
      case $opt in
        tls) on=1 ;;
        skip-verify) tls="$tls
  insecure_skip_verify = true" ;;
        ca=?*)
          ca=${opt#ca=}
          [ -f "$DIR/$ca" ] || die "CA file $ca not found (paths are relative to deploy/monitoring/)"
          tls="$tls
  tls_ca = \"$DIR/$ca\"" ;;
        server-name=?*) tls="$tls
  tls_server_name = \"${opt#server-name=}\"" ;;
        *) die "unknown option '$opt' (expected tls, skip-verify, ca=FILE or server-name=NAME)" ;;
      esac
    done
    if [ -n "$tls$on" ]; then
      tls="  tls_enable = true$tls"
    fi

    input "  addresses = [\"$addr\"]${tls:+
$tls}"
    [ "$name" != "$host" ] && mapping="$mapping      \"$host\" = \"$name\"
"
    count=$((count + 1))
    echo "credo: subscribing to $name at $addr${tls:+ over TLS}"
  done < "$LIST"
}

mapping=""
count=0
seen=" "
if [ "${ZF_GNMI_SIM:-}" != true ] && [ -f "$LIST" ]; then
  read_switches
fi

if [ "$count" -eq 0 ]; then
  input '  addresses = ["zf-gnmi:9339"]'
  echo "credo: no switches in switches.conf (or --sim): subscribing to the simulator at zf-gnmi:9339"
fi

if [ -n "$mapping" ]; then
  cat >> "$GEN" <<EOF

# Rename each switch's source label from its host to its name in switches.conf.
# Order 0, ahead of the processors in telegraf.conf, so they and the series
# they derive see the name.
[[processors.enum]]
  order = 0
  [[processors.enum.mapping]]
    tag = "source"
    [processors.enum.mapping.value_mappings]
$mapping
EOF
fi

# Both named: given --config-directory alone, Telegraf skips its default
# /etc/telegraf/telegraf.conf.
exec /entrypoint.sh "$@" --config /etc/telegraf/telegraf.conf --config-directory "$OUT"
