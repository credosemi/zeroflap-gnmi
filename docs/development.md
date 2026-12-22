# Development

## Build and test

You need Go 1.25+. The Linux binaries are fully static (`CGO_ENABLED=0`), so they can run on a switch without external dependencies.

```bash
make build        # static dist/zf-gnmi-linux-amd64 and dist/zfctl-linux-amd64 (GOARCH=arm64 for ARM switches)
make dist         # the release tarball: both binaries, the systemd unit, the EOS run.sh and config.yaml
make zfctl-windows  # dist/zfctl-windows-amd64.exe, the client for an operator's Windows machine
make sim          # native builds of zf-gnmi, zfctl and the simulators
make test         # unit tests, then the end-to-end suite on both the mlxreg and sysfs transports
make test-race    # the same under the race detector
make vet          # also checks that production builds don't include the fake modules
```

No Go toolchain? Build in a container:

```bash
docker run --rm -v "$PWD:/src" -w /src golang:1.25-alpine sh -c 'apk add make && make dist'
```

`make build` stamps the version from [`VERSION`](../VERSION) into the binary: `zf-gnmi -version` prints it and gNMI
serves it at `credo:/system/version`. A plain `go build` reports `dev`.

The end-to-end suite builds the server and simulator and drives discovery, CDB reads, jobs and failure paths through
gNMI. The fake firmware encodes data the same way the decoder reads it, so these tests guard wiring and regressions;
they don't replace a check on real hardware.

## Simulator

Simulated ZeroFlap modules ([`internal/fakemodule`](../internal/fakemodule/)) run the whole pipeline, collector → store
→ gNMI → `zfctl`, on a dev machine, through either Cumulus transport:

```bash
make sim     # dist/{zf-gnmi,zfctl,mlxreg-sim,zf-gnmi-simsysfs}

# mlxreg transport: point the normal server at the mlxreg stand-in
./dist/zf-gnmi -listen :9339 -mlxreg-bin $PWD/dist/mlxreg-sim -mst-dev sim0 -module-range 0-3 &
# or the sysfs transport (a separate build; production builds never contain the fake modules)
./dist/zf-gnmi-simsysfs -access sysfs -listen :9339 -module-range 0-3 &

./dist/zfctl state                    # managed (the default): staging, each module onboarded
./dist/zfctl telemetry
```

(The simulator and tests may pass a few settings as hidden command-line flags; operators use `config.yaml`.)

| Variable | Purpose |
| --- | --- |
| `CREDO_SIM_MODULES` | The simulated modules, `index:part-number` pairs. Append `@v2` for a telemetry 1.0 module, `@elog2` for revision-2 event logs: `0:CFZ8D8S2M12BA1HW@v2@elog2,1:CFZ4D4S1M12EA1OR` |
| `CREDO_SIM_STATE` | mlxreg-sim's state file (default `<tmp>/credo-mlxreg-sim.json`); delete it to reset. The simsysfs build keeps state in memory |
| `CREDO_SIM_FAIL_FILE` | Module indexes listed here fail every register op, re-read on every op so you can toggle faults live (default `$CREDO_SIM_STATE.fail`) |
| `CREDO_SIM_LOG` | Simulator log level |

The [monitoring stack](monitoring.md) runs the same simulator with 64 modules (`./run.sh up --sim`).

## Repository layout

| Path | What it is |
| --- | --- |
| `cmd/zf-gnmi`, `cmd/zfctl`, `cmd/mlxreg-sim` | The server, the CLI, the `mlxreg` stand-in |
| `internal/collector` | Workers, routines, jobs' tasks, transports (`transport_*.go`), CDB (`cdb.go`), discovery |
| `internal/gnmiserver` | The gNMI service |
| `internal/gnoiserver`, `internal/fwimage`, `internal/fwcache` | gNOI File for firmware uploads; image parsing and checks; the uploaded-image cache |
| `internal/dialout` | Dial-out: OpenConfig gRPC tunnel clients, served by the same gRPC server |
| `internal/store`, `internal/persist` | In-memory data; `state.db` |
| `internal/jobs`, `internal/linkstate`, `internal/model` | Job registry; per-interface view; shared types |
| `internal/config`, `internal/runtimecfg`, `internal/lockfile`, `internal/logging` | Settings; Go runtime limits; single-instance lock; logging |
| `internal/fakemodule`, `internal/e2e` | Simulated modules; end-to-end tests |
| `deploy/` | systemd unit, EOS `run.sh` (`eos/`), default `config.yaml`, `monitoring/` stack |
| `docs/` | The guides linked from the README |
| `yang/` | The YANG model |

See [Architecture](architecture.md) for how the pieces fit together. A change to the served gNMI tree updates
[`yang/credo-telemetry.yang`](../yang/credo-telemetry.yang) in the same change, with a new `revision` statement.
