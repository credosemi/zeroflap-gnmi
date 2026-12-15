# Architecture

A short tour of how the daemon works, for anyone reading the code or tuning it. The governing idea: **the register bus
belongs to the switch, and zf-gnmi is a guest on it.** The platform's own agent (sx_core, XcvrAgent, xcvrd) keeps the
ports alive through that bus, so zf-gnmi optimizes for not disturbing it rather than for its own throughput.

## Components

```
cmd/zf-gnmi  ── wires everything; signals; graceful stop
  internal/collector    one worker per module; routines; jobs' tasks; transports; CDB encode/decode
  internal/store        latest sample per link, event-log buffers, firmware (in memory)
  internal/gnmiserver   Capabilities / Get / Subscribe / Set, served from the store
  internal/gnoiserver   gNOI File for firmware images      internal/fwimage, fwcache   image checks; image cache
  internal/jobs         operator jobs (in-memory ring)       internal/linkstate   per-interface view
  internal/persist      state.db (bbolt): modes + event-log cursors
  internal/dialout      dial-out: gRPC tunnel clients whose sessions the gRPC server serves beside :9339
cmd/zfctl    ── the CLI client          cmd/mlxreg-sim, internal/fakemodule ── the simulator
```

Data flows one way: workers read modules and write the **store**; the **gNMI server** serves only from the store, so
clients never cause register traffic by reading. `Set` requests become jobs on the collector.

## Register transports

The CDB logic (how telemetry, event logs and commands are encoded) is the same on every platform; only the register
transport differs (`internal/collector/transport_*.go`). See [Supported platforms](../README.md#supported-platforms)
for which transport each platform uses.

## One worker per module

Each cage has exactly one goroutine, its **worker**, and it is the only code that touches that module's registers. That
single rule replaces locks: a module's transactions are serial by construction, and nothing else needs to coordinate.

- **The worker keeps its module characterized** in every mode but `down`: it re-reads identity (presence, part
  number, serial) every `probe-interval`, and when a ready ZeroFlap module appears (new, swapped, powered up) it reads
  its static data (firmware, telemetry version, datapaths, breakout fan-out) once and caches it until the identity
  changes (a far end's firmware is also re-read when it comes back; see below). A swap forgets everything recorded
  for the old module.
- **Operator actions are tasks.** A job fans out one task per module in scope; each runs on that module's worker, and
  the job sums the results. Tasks run ahead of any routine that is due (the routine in progress finishes first), and
  tasks on one interface run in the order issued. Jobs on different interfaces run concurrently; a slow or busy module
  delays only itself.
- **One shared budget.** Every bus transaction, from any worker, holds one of `concurrency` daemon-wide op slots. The
  bus budget is global while serialization is local.
- A task runs only on a module the worker has established is a ready ZeroFlap module; otherwise the job records why it
  was skipped (absent, non-Credo, not ready, unreadable).

## Schedules and routines

There is no scheduler and no daemon-wide "sweep". Each worker runs four **routines** on its own clock:

| Schedule | Interval | Routine |
| --- | --- | --- |
| `telemetry` | `poll-interval` (15 s) | Read every datapath's telemetry; replace the interface's rows in the store |
| `event-log` | `event-log-interval` (10 min) | Read new event-log entries after the persisted cursor |
| `time-sync` | `time-sync-interval` (1 h) | Set the module's event-log clock to UTC |
| `auto-shutdown` | `auto-shutdown-interval` (5 min) | Read the local module's auto-shutdown setting and rewrite the desired one if it differs |

- Routines run only in `staging`, `production` and `debug`.
- The auto-shutdown routine also runs as soon as a module is seen becoming ready, and when its desired value
  changes, so a reset doesn't leave the setting off for a whole interval.
- Intervals are **start-to-start** and never stack: a routine that overruns is followed by exactly one more, right
  away, never a catch-up burst.
- Each module's first run is staggered across the first interval, so a switch's reads spread out instead of arriving
  in a burst. The exception is time sync: a module seen becoming ready may have lost its clock (a switch reboot resets
  every module), so it is synced at once.
- `zfctl schedules enable/disable` flips a switch the workers read (in memory only; restarts restore the defaults).
  An interval of `0` disables a schedule.
- The same routine bodies run on demand as jobs (`zfctl telemetry read`, `eventlogs capture`, `time sync`,
  `firmware read`); only the trigger differs.
- Firmware has no schedule. It is read when a module is first seen and after each module of a firmware job, and a far
  end's is re-read when it comes back.
- **A far end coming back:** nothing reads a far end's identity, so the module check never sees it leave. The telemetry
  routine reads every remote link anyway. A far end's firmware is re-read right after the pass that sees it back: a
  link last seen down is up, a link's `link-up-time` went backwards (it restarted between two passes), or it reports
  another serial. One far end is re-read at most once a minute; a change inside that minute is read when it ends.

Routines are not jobs: their outcome is recorded per interface (`zfctl state`) and in the one-minute log summary.

**Onboarding** ([behavior](zfctl.md#onboarding)) is the one job the server starts itself, with origin `automatic`. It
runs inline on the module's worker, which can't queue work onto its own queue:

- **Trigger:** a module becomes ready with a serial that isn't in the onboarded ledger, on a collecting interface.
- **Gating:** until it finishes, the worker holds telemetry and event capture for that module and publishes an
  `onboarding` placeholder.
- **Steps:** a time sync (counted as that routine's run), then a counter reset on both sides of the local end, then
  of each far end (`onboard-far-end`, when `targets` has `Remote`), whatever `sides` says. Only the local end decides
  the outcome: a far end that misses the sync or a clear is a failed link in a completed job. A 2.x module has no
  remote-only command, so if local + all remotes fails it syncs the local end alone.
- **Owed far ends:** a far end not cleared is recorded on the serial's ledger entry. The telemetry pass that first
  sees it up clears it (with a best-effort time sync), retried at most once a minute until it takes.
- **Failures:** retried with doubling backoff, capped at `time-sync-interval`. A job still pending 10 minutes after
  its first attempt (failing, or blocked by mode or readiness) ends failed and is recorded in the ledger as `failed`.
- **Upgrades adopt:** a `state.db` with a schema version but no ledger was written before managed mode. On that
  start, each worker records the module it first finds ready as `adopted`, with no job, even with `managed` off. A
  worker stops adopting once its cage's cable changes or the cage is empty.

## Delivery and state

- **The store** holds the latest sample per link (history belongs in Prometheus), a bounded buffer of recent event-log
  entries per module, and firmware readings. When a worker stores a new entry or a changed reading, the store signals
  every open ON_CHANGE stream, and each stream sends what it has not sent yet.
- **Persistence** is deliberately minimal: `state.db` holds only what can't be rebuilt from the hardware:
  - operation modes and desired auto-shutdown values;
  - event-log cursors, so a restart resumes collection without re-reading every module's log backlog;
  - the onboarded-module ledger, keyed by serial. An entry not seen for 30 days is pruned unless its interface still
    holds that serial; pruning starts a day after startup, so downtime doesn't age entries out.

  Everything else rebuilds from the hardware.

## Being a quiet tenant

- A fixed concurrency cap (no adaptive load) and no speculative reads.
- It never reads the clear-on-read CMIS flag registers the platform relies on.
- CDB completion is detected by polling only the status byte.
- Go CPU parallelism and heap size are capped, so the daemon never crowds the switch's own agents.
- On SONiC the transport also waits for `xcvrd`'s in-flight CDB commands and never writes the CMIS control pages.
- On EOS each CDB conversation goes through Arista's supported CmisSmbus library, holding diagnostic mode only for that
  conversation.
