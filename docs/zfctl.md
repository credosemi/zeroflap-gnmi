# Using zfctl

`zfctl` talks to the daemon over gNMI, so it runs on the switch or anywhere that can reach it.

## Getting zfctl

| Where | How |
| --- | --- |
| On the switch | The [install](install.md) puts it in `/usr/local/bin` |
| On your machine, with Go | `go install ./cmd/zfctl` builds it for your OS into Go's bin directory (`make build` builds the Linux one for the switch) |
| On your machine, with only Docker | `deploy/monitoring/run.sh zfctl <args>` runs it in a container, with the same arguments. File arguments (`--tls-ca`, firmware images) must be under the directory you run it from. Without `--addr` it talks to the [monitoring stack](monitoring.md)'s simulator |

## Connecting

```bash
zfctl --addr switch:9339 telemetry               # --addr defaults to 127.0.0.1:9339
export CREDO_ADDR=switch:9339                    # or set it once for your shell
zfctl --tls-ca server.crt telemetry              # TLS, verified against the switch's certificate
zfctl --tls-skip-verify telemetry                # TLS without verifying the certificate
```

The TLS options are described in [Installing: TLS](install.md#tls). Firmware updates have their own page:
[Updating firmware](firmware.md).

## Reading

| Command | Shows |
| --- | --- |
| `zfctl state` | Each interface's mode, `port_id`, and its last telemetry / event-log / time-sync results |
| `zfctl inventory` | Module identity per cage: vendor, part number, serial, telemetry version (`1.x`/`2.x`), breakout fan-out |
| `zfctl telemetry` | The latest telemetry: link status, rating, SNR, pre/post-FEC, temperature, … |
| `zfctl eventlogs` | Captured module event-log entries |
| `zfctl firmware` | Firmware per module: both banks, which image is running and which is committed |
| `zfctl jobs` | Operator actions, active and recent |
| `zfctl schedules` | The periodic schedules and whether each is enabled |

Every read prints a table by default; `--json` gives everything (for telemetry, every metric plus the eye-height and
FEC-histogram arrays).

## Selecting interfaces and links

The interface is an optional first argument: a name, a list, a range, or `all`. Names are the switch's own (`swpN` on
Cumulus, `EthernetN` on EOS and SONiC).

```bash
zfctl telemetry swp17                   # one interface
zfctl telemetry swp1-8,12,20-22         # ranges; bare numbers borrow the previous prefix
zfctl telemetry -p 0-7                  # by port_id (the 0-based cage index) instead of name
zfctl telemetry swp17 --remote --media  # the far end, media side
zfctl eventlogs swp17 --remote -m 1     # far-end module 1 of a breakout
```

Narrow further with `--target local|remote` (or `--local` / `--remote`), `-m/--module`, and for telemetry `--dport`
and `--side host|media` (or `--host` / `--media`). Each defaults to all.

## Acting

| Command | Does |
| --- | --- |
| `zfctl state set-mode <ifs> <mode>` | Change the [operation mode](../README.md#bring-up-operation-modes) |
| `zfctl telemetry clear <ifs>` | Reset the module's hardware telemetry counters |
| `zfctl telemetry read <ifs>` | Read telemetry now instead of waiting for the schedule |
| `zfctl eventlogs capture <ifs>` | Capture event logs now |
| `zfctl eventlogs clear <ifs>` | Wipe the modules' on-flash event logs |
| `zfctl time sync <ifs>` | Set the modules' event-log clocks to the switch's UTC |
| `zfctl schedules disable <name>` / `enable <name>` | Pause or resume a schedule (`telemetry`, `event-log`, `time-sync`) until restart |
| `zfctl jobs cancel <id>` | Cancel a running job |

Actions take an interface argument (use `all` for every interface) and the same `--target` / `-m` / `--dport` /
`--side` narrowing as reads. Event-log and time-sync actions are per module, so they take `-m` but not `--dport` or
`--side`.

## Jobs

Every action is a **job**. `zfctl` waits for it and prints the result (`set-mode` and the clears take `--no-wait`
to just queue it). To see which interfaces a job succeeded, failed or was blocked on, and why:

```bash
zfctl jobs                         # find the job id
zfctl jobs --id 42 --interfaces    # per-interface results
```

To run many operator actions back-to-back with the least interference, move the interfaces to `provisioning` first,
then back to `staging` when done.
