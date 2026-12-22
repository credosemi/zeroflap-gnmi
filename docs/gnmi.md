# gNMI reference

The full schema is [`yang/credo-telemetry.yang`](../yang/credo-telemetry.yang). Origin `credo`; `Capabilities`
advertises `credo-telemetry 0.2.0`. Encodings: `PROTO` (typed values) and `JSON`. The server listens on `:9339` by
default and also serves gNOI `File` there, for firmware images.

**Prefix target:** a request's prefix `target` is echoed in every response prefix (each notification, and the
`SetResponse`), and left unset when the request has none. A collector reaching many switches through one
[tunnel server](dialout.md) uses it to tell them apart. It is unrelated to the `target[target]` key below.

## Path tree

```
credo:/interfaces/interface[name=swp17][port_id=16]
         /target[target=local|remote]
           /module[module=M]
             /firmware/...                                       per module
             /event-log/entry[uid=U]/...                         per module
             /dport[id=D]/side[side=host|media]/telemetry/...    per datapath
```

| Key | Meaning |
| --- | --- |
| `interface[name]` | The switch's interface name: `swp17` (Cumulus), `Ethernet16` (EOS, SONiC) |
| `interface[port_id]` | The 0-based interface index, the same number on every platform. Select by either key; if given together, they must agree |
| `target` | Which end of the link: `local` (the module plugged into this switch's interface) or `remote` (the module at the other end of the link, reached through it) |
| `module` | The module at that end. `local` is always `0`. `remote` has one module on a straight link, and N on a 1:N breakout |
| `dport[id]` | A link-wide datapath index. At the remote end, dport D belongs to module `D / dports-per-module` |
| `side` | `host` (switch-facing SerDes) or `media` (link-facing SerDes) |

**Telemetry leaves** include `pre-fec-ber`, `snr`, `post-fec-errors`, `fec-bin-max`, `optical-rx-power-min`,
`temperature`, `link-status`, `link-down-counter`, `module-flag` (raw register) and one boolean per flag condition
(`module-flag-temp-high-alarm`, …), and arrays `eye-height[level]` and `fec-histogram[bin]`. Telemetry 1.0 modules add
`laser-temperature`. Event-log entries carry `event-id`, timestamps and detail words; revision-2 entries have
microsecond timestamps and `detail3`/`detail4`.

### Status rows

Every interface in `module-range` has at least one telemetry row. One with no telemetry gets a single row at
`target[local]/module[0]/dport[0]` with no metrics and a `status` leaf:

| `status` | Meaning |
| --- | --- |
| `absent` | Nothing plugged in, or the module could not be read |
| `non-credo` | Not a Credo ZeroFlap module; not polled |
| `low-power`, `powering-up`, `fault`, … | A ZeroFlap module that is not ready |
| `provisioning`, `down` | Not collected because of its [operation mode](../README.md#bring-up-operation-modes) |
| `onboarding` | A new module being [onboarded](zfctl.md#onboarding); collected once that finishes |

### Get-only trees

`credo:/link-state` (each interface's mode, inventory, auto-shutdown setting, onboarding (`onboarding-state`, `-at`,
`-serial`, `-reason`, `-job`; sent only when `managed` is on) and last results; what `zfctl state` and `inventory` show),
`credo:/jobs` (each job carries `origin`: `operator`, or `automatic` for onboarding), `credo:/schedules`,
`credo:/system` (version, server status).

## Subscribing

Pick the kind of data by path; narrow with keys (`interface[name=swp1,swp2]`, `target[target=remote]`, `module[module=1]`,
`dport[id=0]`, `side[side=media]`; a missing key or `*` matches all). Requests with several paths receive their union.

| Path | Receives |
| --- | --- |
| none, or `/interfaces` | everything |
| `/interfaces/interface/target/module/dport/side/telemetry` | telemetry (and status rows) |
| `/interfaces/interface/target/module/event-log` | event-log entries |
| `/interfaces/interface/target/module/firmware` | firmware readings |

A path may continue to a leaf (`…/telemetry/snr`, `…/fec-histogram[bin=3]`). Elements may be left out but not
reordered.

| Kind | SAMPLE | ON_CHANGE | TARGET_DEFINED |
| --- | --- | --- | --- |
| telemetry | every sample interval | rejected | SAMPLE |
| event-log | the buffered entries, every interval | snapshot, then each new entry once | ON_CHANGE |
| firmware | current readings, every interval | snapshot, then each change | ON_CHANGE |

**Subscribe to event logs and firmware ON_CHANGE.** SAMPLE re-sends the whole buffer every tick. ON_CHANGE is pushed
the moment an entry is stored. The server buffers a bounded number of recent entries per module, and a reconnecting
client's snapshot re-sends that buffer, so de-duplicate on `uid`. `updates_only`, `heartbeat_interval` and
`suppress_redundant` are supported. `ONCE` and `POLL` are supported too.

```bash
gnmic -a switch:9339 --insecure -e proto sub --mode stream --stream-mode sample --sample-interval 15s \
  --path 'credo:/interfaces/interface/target/module/dport/side/telemetry'
gnmic -a switch:9339 --insecure -e proto sub --mode stream --stream-mode on_change \
  --path 'credo:/interfaces/interface/target/module/event-log'
```

## Actions (`Set`)

Each `Set` starts a job and returns its id; follow it under `credo:/jobs/job[id=N]`. Keys on the path narrow the scope;
leave a key out to widen it. The `name` key takes a comma-separated list.

| Path ends in | Value | Does | Scope keys |
| --- | --- | --- | --- |
| `…/telemetry/clear-counters` | — | Reset hardware telemetry counters | interface, target, module, dport, side |
| `…/telemetry/run` | — | Read telemetry now | interface, target, module, dport, side |
| `…/event-log/run` | — | Capture event logs now | interface, target, module |
| `…/event-log/clear` | — | Wipe on-module event logs | interface, target, module |
| `…/event-log/sync-time` | — | Set module clocks to the switch's UTC | interface, target, module |
| `…/interface[name]/auto-shutdown/desired` | string `enabled` or `disabled` | Record the interfaces' desired [auto-shutdown](zfctl.md#auto-shutdown); zf-gnmi applies it to their local modules | interface |
| `…/auto-shutdown/run` | — | Read and re-apply auto-shutdown now | interface |
| `…/firmware/run` | — | Re-read firmware now | interface, target, module |
| `…/firmware/update` | JSON `{"image":"<sha256>","run":bool,"commit":bool,"force":bool}` | Download an uploaded image into the inactive bank, and optionally run and commit it | interface, target, module |
| `…/firmware/run-image` | — | Run the image in the inactive bank (`debug` mode only) | interface, target, module |
| `…/firmware/commit` | — | Make the running image the boot image (`debug` mode only) | interface, target, module |
| `…/rating-score-mask` | bool | Whether FEC-bin and link-down counters count toward the rating score | interface, target, module, dport |
| `…/operation-mode` | string | Set the [operation mode](../README.md#bring-up-operation-modes) | interface |
| `…/cmis[page][address]` | bytes | Write module registers (`debug` mode only) | interface, target, module |
| `credo:/schedules/schedule[name]/enabled` | bool | Enable or disable a schedule until restart | — |

```
credo:/interfaces/interface[name=swp17]/telemetry/clear-counters                         # all of swp17
credo:/interfaces/interface[name=swp17]/target[target=remote]/module[module=1]/telemetry/clear-counters
credo:/interfaces/telemetry/clear-counters                                               # every link
```

**Firmware images** are uploaded with gNOI `File.Put` on the same port, under `firmware/` paths only; `File.Stat`
lists them and `File.Remove` deletes one. `…/firmware/update` names an image by its SHA-256, and `target[target=remote]`
updates remote ends. Cancel a firmware job with `credo:/jobs/job[id=N]/cancel`. See [Updating firmware](firmware.md) for
what an update does.

**Module register access.** `Get …/target[target=T]/module[module=M]/cmis[page=P][address=A][length=L]` reads raw
CMIS registers (hex), on either end of the link (`[unit=page]` reads a whole page). `Get …/interface[name]/esd-diagnostic`
runs the local module's ESD self-check (one interface per Get, about 2 s; it restarts the link, so it's disruptive and
needs the interface in `debug`) and answers `telemetry-version`, `status`
(1 = pass, 0 = fail) and, as hex strings with one byte per lane 0–7, the result codes `host` and `media` (`01` success,
`00` uninit, `02` VDD, `04` VSS, `08` check, `10` input signal, `20` PLL, `40` PLL timeout), plus on 1.0 each lane's DSP
slice/lane in `host-rx` and `media-rx`. Because the check restarts the link, a module on a working link answers
`status` 0 with `10` on every host lane and `01` on every media lane; `zfctl esd` decodes the reply and counts that as a
pass (every media lane `01`, every host lane `01` or `10`). Writes are disruptive and only accepted on an interface in `debug`. On SONiC, local
writes are refused because `xcvrd` owns the module's control registers.

**Telemetry 0.8 and 1.0.** zf-gnmi detects each module's Credo telemetry version and speaks the matching command
set, so both can share a switch. One visible difference: 1.0 firmware can only set the clock on the local module alone
or on the local module and every remote end together, so a time sync that includes a remote end syncs all of that
link's remotes.
