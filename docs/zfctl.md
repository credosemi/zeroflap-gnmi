# Using zfctl

`zfctl` talks to the server over gNMI, so it runs on the switch or anywhere that can reach it.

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
| `zfctl state` | Each interface's mode, `port_id`, its module's onboarding, and its last telemetry / event-log / time-sync results |
| `zfctl inventory` | Module identity per interface: vendor, part number, serial, telemetry version (`0.9`/`1.0`), breakout fan-out |
| `zfctl telemetry` | The latest telemetry: link status, rating, SNR, pre/post-FEC, temperature, … |
| `zfctl eventlogs` | Captured module event-log entries |
| `zfctl firmware` | Firmware per module: both banks, which image is running and which is committed |
| `zfctl jobs` | Operator actions and onboardings, active and recent |
| `zfctl schedules` | The periodic schedules and whether each is enabled |
| `zfctl asd` | Desired auto-shutdown against what each module reports, the last check, and why it wasn't applied |

Every read prints a table by default; `--json` gives everything (for telemetry, every metric plus the eye-height and
FEC-histogram arrays).

## Selecting interfaces and links

The interface is an optional first argument: a name, a list, a range, or `all`. Names are the switch's own (`swpN` on
Cumulus, `EthernetN` on EOS and SONiC).

```bash
zfctl telemetry swp17                   # one interface
zfctl telemetry swp1-8,12,20-22         # ranges; bare numbers borrow the previous prefix
zfctl telemetry -p 0-7                  # by port_id (the 0-based interface index) instead of name
zfctl telemetry swp17 --remote --media  # the remote end, media side
zfctl eventlogs swp17 --remote -m 1     # remote-end module 1 of a breakout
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
| `zfctl asd enable <ifs>` / `disable <ifs>` | Set the interfaces' desired [auto-shutdown](#auto-shutdown) and apply it (waits up to `--wait` 30 s; `--no-wait` to only record it) |
| `zfctl asd check <ifs>` | Read and re-apply auto-shutdown now |
| `zfctl firmware read <ifs>` | Re-read firmware now, local and remote ends (changes nothing on the module) |
| `zfctl esd <ifs>` | Run the modules' [ESD self-check](#esd-self-check) and show pass or fail per lane |
| `zfctl schedules disable <name>` / `enable <name>` | Pause or resume a schedule (`telemetry`, `event-log`, `time-sync`, `auto-shutdown`) until restart |
| `zfctl jobs cancel <id>` | Cancel a running job |

Actions take an interface argument (use `all` for every interface) and the same `--target` / `-m` / `--dport` /
`--side` narrowing as reads. Event-log and time-sync actions are per module, so they take `-m` but not `--dport` or
`--side`.

## Auto-shutdown

A ZeroFlap module can shut itself down when it detects an unhealthy condition: it goes to the CMIS fault state with
Fault Cause `0x26` and logs event `0x0C` ("Auto Shutdown"). The feature is off by default and the module forgets it on
every reset or power cycle, so zf-gnmi keeps a desired value per interface (saved in `state.db`; interfaces nobody has
set get `auto-shutdown-default`) and re-applies it to the **local** module:

- as soon as it sees the module become ready (insertion, power-up, a firmware job's reset);
- right after the desired value changes, even with the schedule disabled;
- every `auto-shutdown-interval` (5 min), which bounds how long a reset zf-gnmi didn't see leaves it off.

It writes modules only in a collecting mode (`staging`, `production`, `debug`); the remote end is left to the switch it
is plugged into. Getting a module out of an auto-shutdown fault is an operator action (a reset or power cycle): zf-gnmi
never does it, and the reset clears the setting until the next check re-applies it.

```bash
zfctl asd                          # desired vs what each module reports, last check, why not
zfctl asd enable swp1-8            # record and apply (waits up to --wait 30s for the modules)
zfctl asd disable all
zfctl asd check swp1               # read and re-apply now, as a job
```

`zfctl state` shows a faulted module's cause in the MODULE column (`fault (auto-shutdown)`).

## ESD self-check

`zfctl esd` asks each interface's **local** module for the ESD (electrostatic discharge) status its DSP detected. It
takes about 2 s per module and **restarts the link**, which drops for some seconds, so zf-gnmi runs it only on an
interface in `debug` (`zfctl state set-mode <ifs> debug`) and refuses it otherwise. The module reports a status byte
and a result code for each of its eight host and eight media lanes: `success`, `uninit`, `vdd-err`, `vss-err`,
`chk-err`, `input-signal-err`, `pll-err` or `pll-timeout`. On telemetry 1.0 it also gives each lane's DSP slice and
lane (`--lanes`, or `dsp` in `--json`: slice in the top 3 bits, lane in the low 5).

**Pass or fail is decided by the lanes.** The restart takes the host input away while the check runs, so a module on
a working link reports `input-signal-err` on every host lane and a fail status (`0x00`). zfctl passes a module when
every **media** lane reports `success` and every **host** lane `success` or `input-signal-err`; anything else fails it,
whatever the status byte says. The table shows the module's own status in MODULE STATUS, and HOST LANES and MEDIA LANES
list only the lanes that fail this rule.

`all` checks every interface in `debug` with a ready Credo module, eight at a time. The command exits non-zero when
any module fails or can't run the check. Run again within a few seconds, a module reports `uninit` on every lane:
wait before repeating a check.

```bash
zfctl state set-mode swp1-8 debug  # the check restarts the link: debug only
zfctl esd swp1                     # one interface: RESULT, MODULE STATUS, and the lanes that fail
zfctl esd all                      # every ready Credo module in debug
zfctl esd swp1-8 --lanes           # every lane's code (and DSP slice/lane on 1.0)
zfctl esd all --json
```

## Onboarding

With `managed` on (the default), zf-gnmi onboards each module the first time it sees its serial: it syncs the
module's clock, clears its counters at both ends, then collects from it. Onboarded serials are kept in `state.db`,
so a restart onboards nothing again while a swapped-in module is onboarded like a new one.

A remote end that can't be reached (its host off, the link down) doesn't hold onboarding up: it is cleared the first
time telemetry sees it up, even after a restart. Remote ends are left alone with `onboard-far-end: false` or when
`targets` leaves out `Remote`.

Onboarding leaves alone:

- **Event logs:** entries are timestamped, so those from before the install stay as the module's history. Clear
  them with `zfctl eventlogs clear` if you want.
- **Modules already installed when upgrading** from a version without managed mode (`adopted`).

| ONBOARD | Meaning |
| --- | --- |
| `pending` | Waiting for a collecting mode or its next attempt |
| `running` | Onboarding now |
| `done` | Onboarded (`far end not cleared yet` while a remote end is still to be cleared) |
| `failed (…)` | Gave up after 10 minutes of retries; collected anyway, never retried |
| `skipped (no serial)` | The module reports no serial |
| `skipped (no state store)` | `state.db` couldn't be opened (see the startup log) |
| `skipped (canceled by operator)` | The onboard job was canceled |
| `skipped (adopted)` | Installed before the upgrade to managed mode |
| `-` | `managed` is off, or no module seen |

A skipped module is collected as it is. Each onboarding is an `onboard` job with ORIGIN `automatic` in `zfctl jobs`;
its log shows failed attempts, and `zfctl jobs cancel <id>` skips that module for good.

A module is cleared only when it first shows up, so a failed one is not retried on its own. Once it is fixed,
onboard it by hand (ONBOARD keeps showing `failed`):

```bash
zfctl time sync swp5
zfctl telemetry clear swp5
```

## Jobs

Every action is a **job**. `zfctl` waits for it and prints the result (`set-mode` and the clears take `--no-wait`
to just queue it). The ORIGIN column tells an operator's job from one the server started itself (`automatic`:
[onboarding](#onboarding)). To see which interfaces a job succeeded, failed or was blocked on, and why:

```bash
zfctl jobs                         # find the job id
zfctl jobs --id 42 --interfaces    # per-interface results
```

To run many operator actions back-to-back with the least interference, move the interfaces to `provisioning` first,
then back to `staging` when done.
