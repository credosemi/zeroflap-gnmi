# zf-gnmi — on-switch collector and gNMI server (Go)

One static Go binary runs on each switch.

- **Collects:** it reads ZeroFlap modules over the switch's own register interface (mlxreg or sysfs on Cumulus, an EOS
  transport on Arista, a SONiC transport).
- **Holds, in memory:** the latest telemetry per link, a ring of the last 64 event-log entries per link, and firmware
  readings.
- **Serves:** gNMI on `:9339` (Capabilities, Get, Subscribe, Set), plus gNOI File for firmware images. With dial-out
  it also serves the same over OpenConfig gRPC tunnels it opens to tunnel servers (`internal/dialout`).

`zfctl` is its CLI client. `README.md` is the user-facing overview (quickstart, platforms, install, operation
modes); the detailed guides are in `docs/` (install, zfctl, firmware, monitoring, dashboards, gNMI reference,
configuration, architecture, development). Keep them in step with behavior changes.

| Path | What it is |
| --- | --- |
| `cmd/zf-gnmi` | The server: wires collector, store, gNMI server, TLS (`-tls-cert`/`-tls-key`), single-instance lock |
| `cmd/zfctl` | CLI client (`state`, `inventory`, `telemetry`, `jobs`, `set-mode`, clears, time sync, `firmware update/run/commit/abort/images` in `firmware.go`, `asd` in `asd.go`, the ESD self-check `esd` in `esd.go`). `telemetry`, `eventlogs` and `firmware` Get only their kind, scoped to the interfaces/target/module (and dport/side) asked for |
| `cmd/mlxreg-sim` | Stand-in for mstflint's `mlxreg`, backed by fake modules |
| `internal/collector` | Per-module workers and schedules (telemetry `poll-interval` 15 s, event logs 10 min, time sync 1 h, auto-shutdown check 5 min), transports, CDB decode, operator jobs |
| `internal/gnmiserver` | The gNMI service (see its `AGENTS.md`) |
| `internal/dialout` | Dial-out over the OpenConfig gRPC tunnel: one tunnel client per `dial-out` server, and a `net.Listener` of tunnel sessions the gRPC server serves beside `:9339` |
| `internal/gnoiserver` | gNOI File on `firmware/` paths only: image upload, list and delete over the cache |
| `internal/fwimage`, `internal/fwcache` | Firmware image parsing and checks; the uploaded-image cache in `zf-gnmi-data/firmware/` |
| `internal/store` | Latest sample per link, event-log ring, firmware: in memory only |
| `internal/model` | Shared types (`Sample`, `EventLogEntry`, `FirmwareSample`, `Job`, operation modes) |
| `internal/persist` | bbolt state store in `zf-gnmi-data/state.db`: interface modes, desired auto-shutdown, event-log cursors and the onboarded-module ledger |
| `internal/jobs`, `internal/linkstate` | Job registry; the per-interface view (mode, inventory, routine results) |
| `internal/config`, `internal/runtimecfg` | Flags, env and `config.yaml`; Go runtime limits |
| `internal/fakemodule` | Simulated ZeroFlap modules, compiled only into `simsysfs` builds (`make check-prod-deps` enforces this) |
| `internal/e2e` | Black-box end-to-end tests against the simulator, on both the `mlxreg` and `sysfs` transports |
| `deploy/` | `zf-gnmi.service` (systemd, installs to `/opt/zf-gnmi`), `eos/run.sh` (ProcMgr), default `zf-gnmi-data/config.yaml`, and `monitoring/` (Telegraf → Prometheus → Grafana, plus a simulator profile) |
| `yang/` | The published YANG model of the served tree |

## Build and test

- **`make test`, `make build`, `make dist` and `make sim`** are the canonical targets. `make build` writes static
  `dist/zf-gnmi-linux-amd64` and `dist/zfctl-linux-amd64`; `dist/` is gitignored.
- **Without a local Go toolchain,** run Go in the image the Dockerfile builds with, mounting the source. In Git Bash on
  Windows, set `MSYS_NO_PATHCONV=1`, or `/src`- and `/tmp`-style paths get rewritten into Windows paths.

  ```bash
  docker run --rm -v "$PWD:/src" -w /src golang:1.25-alpine sh -c \
    'go vet ./... && go test $(go list ./... | grep -v /internal/e2e) \
     && go test -count=1 ./internal/e2e/ && CREDO_E2E_TRANSPORT=sysfs go test -count=1 ./internal/e2e/'
  ```

- **Version:** `VERSION` holds zf-gnmi's release version (semver), bumped by hand when the binary changes. It is
  independent of git tags. `make build` stamps it into the binary (`-X main.version`); `zf-gnmi -version` prints it and
  `credo:/system/version` serves it. A plain `go build` reports `dev`.
- **`zf-gnmi -check-config`** loads and validates `zf-gnmi-data/config.yaml` from the working directory (and the TLS key
  pair it names) the way a start would, then exits 0, or 2 with the reason. No lock, no hardware, so an installer can
  run it on a new binary before stopping the running one.
- **Simulator:** `docker build -f deploy/monitoring/Dockerfile -t zf-gnmi-sim .`
  - Run it with `-mlxreg-bin=/usr/local/bin/mlxreg-sim -mst-dev=sim0 -module-range=0-3`.
  - Managed (the default), interfaces start in `staging` and each module is onboarded, then collected. With
    `-managed=false` they start in `provisioning` and collect nothing until `zfctl state set-mode all staging`.
- **gofmt on a CRLF checkout:** with Windows line endings, `gofmt -l` lists every file. Check formatting on a
  CRLF-stripped copy.

## Things to know

- **One collector per switch.** Nothing else may read the same modules while zf-gnmi runs (another collector, the
  vendor's cable tools in a loop): reads fail (`mlxcables` exit 2 or timeouts) or return the wrong CMIS page, because
  CMIS page select is shared state on the module.
- **The YANG model `yang/credo-telemetry.yang` is published.** Keep it in step: any change to the served gNMI tree
  (paths, leaves, keys, actions, job kinds, Set values) updates it in the same change, with a new `revision`
  statement. Details in `internal/gnmiserver/AGENTS.md`.
- **Clients depend on the schema revision 2 tree:** `interfaces/interface/target/module/...`, with event logs and
  firmware per module. Changing it breaks every client at once. Keep working:
  - a request with no path (or `/interfaces`) gets everything (`zfctl`, the e2e suite);
  - Telegraf opens one stream: `…/target/module/dport/side/telemetry` SAMPLE, and `…/target/module/event-log` and
    `…/target/module/firmware` ON_CHANGE;
  - See `internal/gnmiserver/AGENTS.md`.
- **SAMPLE re-sends the selected kind in full every tick.** On a 64-port switch with a full event ring that was 17k
  entries (7.4 MB) per tick, so event logs and firmware should be subscribed ON_CHANGE (each entry once).
- **Running on a switch:**
  - It finds `zf-gnmi-data/` (`config.yaml`, `state.db`) in its **working directory**, so start it from its install
    directory (`docs/install.md` covers the systemd unit, EOS ProcMgr and the management VRF).
  - A restart without `state.db` onboards every module again (clearing its counters) when managed. Unmanaged, run
    `zfctl state set-mode all staging`.
  - `pkill` (SIGTERM) is a graceful stop: open gNMI streams end at once with `Unavailable` (clients reconnect),
    in-flight Gets and Sets get `stop-timeout` (10 s), and the collector up to 15 s for cleanup. Check `pgrep` before
    starting another copy.
- **Grafana dashboards are generated** by `deploy/monitoring/grafana/gen/` (one module per page, with a `PAGES` list):
  edit the scripts and rerun `python generate.py`, never the JSON. `docs/dashboards.md` maps each dashboard to its
  module and the recording rules it reads.
- **Telemetry events are detected in Telegraf,** by `deploy/monitoring/telegraf/telemetry_events.star`, comparing each
  link's consecutive samples. Its flag bits follow `decode.go` (bit 0 = temp high alarm).
- **Device Events reads `credo_eventlogentry_captured`,** a copy of each event-log entry that
  `deploy/monitoring/telegraf/eventlog_entries.star` sends once, valued by its capture time (ms), so the dashboard pages
  newest first by Captured At. `credo_eventlog_entry_event_id` still passes through untouched too, for Device Events'
  and Telemetry Events' own Module variable. zf-gnmi streams only entries captured after Telegraf subscribes, so a
  restart doesn't re-send older ones.
- **Managed mode (`managed`, default on):** onboarding is in `internal/collector/onboard.go`. It runs inline on the
  module's worker, which can't `fanOut` onto its own queue (that deadlocks). It clears counters at both ends (the
  switch owns its remote ends; `onboard-far-end`), never event logs. A remote end it can't reach is owed in the
  ledger and cleared from the telemetry pass that first sees it up (`settleFarEnds`). The e2e launcher passes
  `-managed=false` unless a test opts in, so the older tests keep their provisioning and seeded-counter assumptions.
- **Clearing event logs:** the `event-log/clear` job wipes the device log, resets zf-gnmi's cursor, and deletes those
  entries from what it serves. Clients that keep their own copy rely on all three.
