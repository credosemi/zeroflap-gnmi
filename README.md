# zf-gnmi

Telemetry for Credo ZeroFlap modules, served over standard **gNMI** from the switch the modules are plugged into.

`zf-gnmi` is one static Go binary that runs on the switch. It finds the ZeroFlap modules in the switch's cages, reads
their telemetry, event logs and firmware over the switch's own register interface, and serves the results to any gNMI
client. This repository contains:

| Component | What it is |
| --- | --- |
| **`zf-gnmi`** | The on-switch daemon: collector + gNMI server (`Capabilities`, `Get`, `Subscribe`, `Set`) on `:9339`, plus gNOI `File` for firmware image upload |
| **`zfctl`** | A command-line gNMI client for reading data, running operator actions and updating module firmware, no other tooling needed |
| **Monitoring stack** ([`deploy/monitoring/`](deploy/monitoring/)) | A reference Telegraf → Prometheus → Grafana pipeline with ready-made reference dashboards |
| **Simulator** | Simulated ZeroFlap modules, so the whole pipeline runs locally with no switch |
| **YANG model** ([`yang/credo-telemetry.yang`](yang/credo-telemetry.yang)) | The gNMI schema (origin `credo`, `credo-telemetry 0.2.0`) |

```
┌─ switch ─────────────────────────────────────────────┐
│ ZeroFlap modules ◄── register bus ──► zf-gnmi :9339  │──gNMI──► zfctl
│                  (mlxreg / sysfs /                   │──gNMI──► Telegraf ─► Prometheus ─► Grafana
│                   CmisSmbus / optoe)                 │──gNMI──► any gNMI client (gnmic, your collector)
└──────────────────────────────────────────────────────┘
```

> [!WARNING]
> **zf-gnmi is a debug tool in active development, not yet ready for production workflows.** Expect behavior,
> settings and the gNMI schema to change between releases. On SONiC in particular, zf-gnmi's CDB commands can collide
> with the ones `xcvrd` sends to the same modules; see [Supported platforms](#supported-platforms).

---

## Try it without hardware

The fastest way to see what the tool does is the monitoring stack with its built-in simulator: a `zf-gnmi` backed by
64 simulated modules, plus Telegraf, Prometheus and Grafana. You need Docker with Compose.

```bash
cd deploy/monitoring
./run.sh up          # builds zf-gnmi + the simulator and starts everything
```

Then open:

| Service | URL |
| --- | --- |
| Grafana | <http://localhost:3009> (anonymous viewer; `admin` / `admin` to edit) |
| Prometheus | <http://localhost:9090> |
| Telegraf's metrics | <http://localhost:9273/metrics> |
| The simulated gNMI server | `localhost:9339` |

Talk to the simulated server with `zfctl`. `./run.sh zfctl` runs it in a container, so there is nothing to build:

```bash
./run.sh zfctl state                 # every interface and its operation mode
./run.sh zfctl inventory             # what is plugged in each cage
./run.sh zfctl telemetry             # live telemetry table
./run.sh zfctl eventlogs swp1        # captured module event-log entries
```

A `zfctl` built on your machine ([Getting zfctl](#getting-zfctl)) works too, with no options: the simulator is
published on `localhost:9339`, zfctl's default address.

`./run.sh down` stops the stack (`-v` also deletes the Prometheus and Grafana volumes).

---

## Supported platforms

The CDB logic (how telemetry, event logs and commands are encoded) is the same everywhere; only the register transport
differs. The platform is detected at startup (`platform: auto`) from `/etc/Eos-release`, `/etc/sonic/sonic_version.yml`
or `/etc/cumulus/`.

| Platform | Register transport | Runtime requirements | Status |
| --- | --- | --- | --- |
| **Cumulus Linux** (NVIDIA Spectrum) | sx_core sysfs EEPROM tree (default when present), else `mlxreg` (mstflint MCIA) | none beyond the switch image (`mstflint` for the `mlxreg` path) | Validated on hardware |
| **SONiC**, NVIDIA/Mellanox | sx_core sysfs, as on Cumulus | `pmon`/`xcvrd` running (module identity comes from STATE_DB) | Identity validated; transport not yet signed off |
| **SONiC**, other vendors | the module's optoe EEPROM file (`pread`/`pwrite`), discovered once through `sonic_platform`; one `sonic_platform` call per op as a fallback | `pmon`/`xcvrd` running; `python3` with `sonic_platform` | Validated on hardware |
| **Arista EOS** | A short Python worker per operation on Arista's CmisSmbus library (the library behind `cmisReg.py`), holding the module in diagnostic mode for one CDB conversation | the EOS image | Validated on hardware |

- **EOS: the cmisReg path is the only transport for now.** Each operation costs about a second (starting the worker),
  which is fine for the default schedules. A faster native EOS transport is planned once EOS 4.37.x is released: that
  release is expected to support CDB commands natively through a documented interface, and zf-gnmi will move to it
  then.
- **Check that `:9339` is free.** Cumulus, SONiC and EOS can each run their own native gNMI server on `:9339`. If
  the switch's server is enabled (on SONiC it usually is), run zf-gnmi on another port: `listen: :9340`, or any
  free port.
- **SONiC: xcvrd shares the modules.** `xcvrd` sends its own CDB commands (such as its periodic firmware reads) to
  the same modules. zf-gnmi waits for commands `xcvrd` already has in flight, but the two can still collide, which can
  fail a zf-gnmi operation or one of `xcvrd`'s. Use zf-gnmi on SONiC for debugging, not continuous production
  collection.
- **One collector per switch.** Don't run zf-gnmi alongside another tool that issues CDB commands to the same
  modules; the two will corrupt each other's conversations. zf-gnmi enforces one instance of itself per switch with a
  lock file.

---

## Build

You need Go 1.25+. `make build` cross-compiles Linux binaries for the switch from any OS; they are fully static
(`CGO_ENABLED=0`), so they drop straight on. `make dist` packages them for installing.

```bash
make build                   # dist/zf-gnmi-linux-amd64, dist/zfctl-linux-amd64
make build GOARCH=arm64      # ARM switches
make zfctl-windows           # dist/zfctl-windows-amd64.exe, for an operator's Windows machine
make dist                    # dist/zf-gnmi-<version>-linux-amd64.tar.gz: binaries, unit, EOS run.sh, config.yaml
```

No Go toolchain? Build in a container:

```bash
docker run --rm -v "$PWD:/src" -w /src golang:1.25-alpine sh -c 'apk add make && make dist'
```

---

## Install on a switch

On Cumulus or SONiC, copy the tarball to the switch and install the binaries and the systemd unit:

```bash
# On your machine
make dist
scp dist/zf-gnmi-*-linux-amd64.tar.gz admin@switch:

# On the switch
tar -xzf zf-gnmi-*-linux-amd64.tar.gz && cd zf-gnmi-*-linux-amd64
sudo install -D -m 755 zf-gnmi /opt/zf-gnmi/zf-gnmi
sudo install -m 755 zfctl /usr/local/bin/zfctl
sudo install -m 644 zf-gnmi.service /etc/systemd/system/
sudo systemctl daemon-reload && sudo systemctl enable --now zf-gnmi

zfctl state                  # every cage's interface, in staging, its module onboarded
```

zf-gnmi creates `/opt/zf-gnmi/zf-gnmi-data/` for its state on first start and needs no configuration file. If the
switch's own gNMI server holds `:9339`, give zf-gnmi another port first
([Changing settings](docs/install.md#changing-settings)).

[docs/install.md](docs/install.md) covers Arista EOS (ProcMgr), upgrades, settings, the management VRF, TLS and the
file layout.

---

## Bring-up: operation modes

Every interface has an **operation mode** that decides what zf-gnmi does with it. **A fresh install starts every
interface in `staging`** (`provisioning` with `managed: false`).

| Mode | Identifies the module | Collects telemetry, event logs, time sync | Operator actions | Disruptive actions (register writes, firmware run and commit) |
| --- | --- | --- | --- | --- |
| `provisioning` (default with `managed: false`) | ✅ | ❌ | ✅ | ❌ |
| `staging` (default) | ✅ | ✅ | ✅ | ❌ |
| `production` | ✅ | ✅ | ✅ | ❌ |
| `debug` | ✅ | ✅ | ✅ | ✅ |
| `down` | ❌ | ❌ | only `set-mode` | ❌ |

`staging` and `production` behave the same today; they exist so you can label interfaces. `down` leaves the module
completely alone.

### Managed mode (the default)

zf-gnmi needs no bring-up. The first time it sees a module, it **onboards** it: it syncs the module's clock and
clears its counters at both ends, then starts collecting. Modules already installed when you upgrade from a version
without managed mode are left as they are. See [Onboarding](docs/zfctl.md#onboarding).

**The switch owns its cables.** zf-gnmi treats the switch as the owner of every module on its cables, far ends
included, since it is built for switch-to-NIC networks where the NIC side has no comparable control. Onboarding and
other destructive actions reach the far end from the switch. On a switch-to-switch link, set `onboard-far-end: false`
on one of the two switches ([configuration](docs/configuration.md)).

### Unmanaged

Set `managed: false` ([configuration](docs/configuration.md)) to bring interfaces up yourself:

```bash
zfctl state                          # every interface, all in provisioning
zfctl inventory                      # fills in on its own as modules are identified
zfctl time sync all                  # set the modules' event-log clocks now
zfctl state set-mode all staging     # start collecting (or name interfaces: swp1-8,12)
```

Promotion takes effect on each schedule's next run: telemetry within `poll-interval` (15 s), event logs within
`event-log-interval` (10 min), clock sync within `time-sync-interval` (1 h). The `time sync` step matters because a
module whose clock was never set (new or power-cycled) stamps its event-log entries 1970 until it is synced.

Modes you set are saved in `state.db`, survive restarts and upgrades, and win over the default.

---

## Using zfctl

`zfctl` talks to the daemon over gNMI, so it runs on the switch or anywhere that can reach it.

### Getting zfctl

- **On the switch:** the install puts it in `/usr/local/bin`.
- **On your machine, with Go:** `go install ./cmd/zfctl` builds it for your OS into Go's bin directory
  (`make build` builds the Linux one for the switch).
- **On your machine, with only Docker:** `deploy/monitoring/run.sh zfctl <args>` runs it in a container. It takes the
  same arguments, and file arguments (`--tls-ca`, firmware images) must be under the directory you run it from.

### Commands

```bash
export CREDO_ADDR=switch:9339         # or --addr; defaults to 127.0.0.1:9339
zfctl state                           # each interface's mode and last results
zfctl inventory                       # module identity per cage
zfctl telemetry swp1-8 --remote       # latest telemetry, far ends of swp1-8
zfctl eventlogs swp17                 # captured event-log entries
zfctl telemetry clear swp17           # an action: runs as a job and prints the result
zfctl firmware update swp6 IMAGE.bin  # download firmware into the inactive bank
```

[docs/zfctl.md](docs/zfctl.md) has every command and how to select interfaces, ends, modules and sides.
[docs/firmware.md](docs/firmware.md) covers firmware updates.

---

## Monitoring

To point the [monitoring stack](deploy/monitoring/) at real switches, list them in `deploy/monitoring/switches.conf`
and start it:

```bash
cd deploy/monitoring
cp switches.conf.example switches.conf     # one line per switch: name, host:port, TLS options
./run.sh up
```

A switch running with `managed: false` needs its interfaces promoted, or the dashboards stay empty:

```bash
./run.sh zfctl --addr 10.0.0.11:9339 state set-mode all staging   # add --tls-ca certs/… for a TLS switch
```

(or `zfctl state set-mode all staging` on the switch itself). Set `GRAFANA_ADMIN_PASSWORD` before exposing Grafana
beyond your machine. [docs/monitoring.md](docs/monitoring.md) covers
`switches.conf`, the settings and how to feed your own Telegraf.

---

## Dial-out

When a collector can't reach the switch (NAT, a one-way firewall, no listening ports allowed), zf-gnmi can connect out
instead, to a tunnel server such as gnmic's, over the OpenConfig gRPC tunnel. Collectors then reach every switch
through it, with all of gNMI and gNOI available. Dial-in keeps working beside it, or can be turned off.
[docs/dialout.md](docs/dialout.md) covers the setup and its TLS options.

---

## Documentation

| Guide | Covers |
| --- | --- |
| [Installing](docs/install.md) | Cumulus and SONiC (systemd), Arista EOS (ProcMgr), upgrades, settings, TLS, file layout |
| [Using zfctl](docs/zfctl.md) | Every read and action, selecting interfaces and links, jobs |
| [Updating firmware](docs/firmware.md) | Download, run and commit; far ends; per-platform behavior |
| [Monitoring stack](docs/monitoring.md) | `switches.conf`, settings, dashboards, Telegraf, bringing your own pipeline |
| [How the dashboards are built](docs/dashboards.md) | Telegraf, recording rules and the dashboard generator; changing a dashboard |
| [Dial-out](docs/dialout.md) | Connecting out to a tunnel server; certificates; a gnmic example |
| [gNMI reference](docs/gnmi.md) | Path tree, subscriptions, `Set` actions, register access |
| [Configuration](docs/configuration.md) | Every `config.yaml` setting, logging |
| [Architecture](docs/architecture.md) | Workers, schedules, delivery and how the daemon stays out of the switch's way |
| [Development](docs/development.md) | Building, testing, the simulator, repository layout |

---

## Limitations

- The server holds only the latest sample per link; keep history in Prometheus or your own time-series store.
- Remote-end (`target=remote`) data needs the far end reachable through the module's CDB; if it isn't, collect `Local`
  only (`target: Local`).
- Only register bank 0 is reachable through module register access.
- Schedule enable/disable is not persisted across restarts.
- On SONiC, `pmon`/`xcvrd` must be running for identity reads, and zf-gnmi's CDB commands can collide with `xcvrd`'s.

---

## Roadmap

- **Improved CDB access on Arista EOS:** a native transport using the CDB support expected in EOS 4.37.x, in place of
  today's cmisReg worker.
- **Native SONiC integration:** CDB access that goes through or coordinates with SONiC's own transceiver
  management (`xcvrd`), so the two no longer contend for the same modules.
- **Managed mode:** zf-gnmi performs operations by itself in response to module and switch events.
