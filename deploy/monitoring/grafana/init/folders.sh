#!/bin/sh
# Nest the provisioned folder under PILOT - Prometheus: PILOT - Prometheus >
# Example Dashboards.
#
# Grafana's file provisioning only creates top-level folders, so the
# credo-datacenter provider starts out next to PILOT - Prometheus. Once
# Grafana is up this moves it (by its fixed uid) under PILOT - Prometheus,
# which is found by title because that provider predates fixed uids. A move
# is stored in Grafana's database, so it holds across restarts; running again
# is a no-op. Exits non-zero until the folder exists, and compose restarts it
# until then.
#
# credo-eventlogs provisions straight into PILOT - Prometheus itself
# (dashboards.yml), so it needs no move here.
set -eu

G="${GRAFANA_URL:-http://grafana:3000}"
AUTH="admin:${GF_SECURITY_ADMIN_PASSWORD:-admin}"

until curl -sf "$G/api/health" >/dev/null; do sleep 2; done

# rename <folder uid> <title>
rename() {
  folder=$(curl -sf -u "$AUTH" "$G/api/folders/$1") || { echo "$1 folder not provisioned yet"; exit 1; }
  # Strip ancestors so top-level title/version parsing doesn't pick parent fields.
  base=$(echo "$folder" | sed 's/"parents":\[[^]]*\]//')
  title=$(echo "$base" | sed -n 's/.*"title":"\([^"]*\)".*/\1/p')
  if [ "$title" = "$2" ]; then
    echo "$2 title already set"
    return
  fi
  version=$(echo "$base" | sed -n 's/.*"version":\([0-9][0-9]*\).*/\1/p')
  [ -n "$version" ] || { echo "could not read version for $1"; exit 1; }
  curl -sf -u "$AUTH" -X PUT -H "Content-Type: application/json" \
    -d "{\"title\":\"$2\",\"version\":$version}" "$G/api/folders/$1" >/dev/null
  echo "renamed $1 to $2"
}

# nest <folder uid> <name> <parent uid>
nest() {
  folder=$(curl -sf -u "$AUTH" "$G/api/folders/$1") || { echo "$2 folder not provisioned yet"; exit 1; }
  # The folder's own parent: the "parents" list holds every ancestor, each
  # with a parentUid of its own, so it goes first.
  parent=$(echo "$folder" | sed 's/"parents":\[[^]]*\]//' | sed -n 's/.*"parentUid":"\([^"]*\)".*/\1/p')
  if [ "$parent" = "$3" ]; then
    echo "$2 already in place"
    return
  fi
  curl -sf -u "$AUTH" -X POST -H "Content-Type: application/json" \
    -d "{\"parentUid\":\"$3\"}" "$G/api/folders/$1/move" >/dev/null
  echo "moved $2 under $3"
}

# Top-level folders only, so a nested folder named PILOT - Prometheus can't match.
credo_uid=$(curl -sf -u "$AUTH" "$G/api/folders?limit=1000" \
  | sed -n 's/.*"uid":"\([^"]*\)","title":"PILOT - Prometheus".*/\1/p')
[ -n "$credo_uid" ] || { echo "PILOT - Prometheus folder not provisioned yet"; exit 1; }

rename credo-datacenter "Example Dashboards"
nest credo-datacenter "Example Dashboards" "$credo_uid"
