# internal/gnmiserver — the gNMI service

This is the contract every client sees: zfctl, Telegraf/Grafana and any other gNMI subscriber. The path model is in
`../../docs/gnmi.md` (origin `credo`); the tree is schema revision 2 (Capabilities: `credo-telemetry 0.2.0`).

The published YANG model, `../../yang/credo-telemetry.yang`, describes this tree. Any change to what this package
serves or accepts (a path, leaf, key, action, job kind or Set value) updates the YANG in the same change, with a new
`revision` statement saying what changed. Nothing checks the two against each other, so it is on the change author.

The published YANG model, `../../yang/credo-telemetry.yang`, describes this tree. Any change to what this package
serves or accepts (a path, leaf, key, action, job kind or Set value) updates the YANG in the same change, with a new
`revision` statement saying what changed. Nothing checks the two against each other, so it is on the change author.

| File | What it does |
| --- | --- |
| `server.go` | `Capabilities`, `Get`, and `Set` dispatch; the `suppress_redundant` filter. A nil `Actioner` makes Set unimplemented. |
| `subscribe.go` | `Subscribe`: ONCE, POLL, and STREAM with per-subscription SAMPLE / ON_CHANGE / TARGET_DEFINED, `updates_only`, heartbeats |
| `paths.go` | Builds notifications (`notificationFor`, `eventNotificationFor`, `firmwareNotificationFor`); parses Set paths; renders the Get-only views (`link-state`, `jobs`, `schedules`) |
| `selector.go` | Which kinds, records and leaves a Get or Subscribe path selects |
| `state_store.go` | The `state-store` Get view |
| `system.go` | The `system` Get view: `system/version`, the daemon's build version (`SetVersion`) |
| `ports.go` | `port_id`: added beside every `interface[name]` key on the way out, resolved to `name` on the way in (collector's `PortID`/`Interface`) |
| `firmware.go` | Firmware-update Set actions (`…/firmware/{update,run-image,commit}`) and the `firmware-images` Get view over the image cache (`SetFirmwareImages`). Image upload is gNOI File, in `../gnoiserver`, on the same gRPC server |

## Behaviour clients rely on

- **Tree:** `interfaces/interface[name]/target[target]/module[module]/`, then `dport[id]/side[side]/telemetry`,
  `event-log/entry[uid]` or `firmware`. Event logs and firmware are per module (no dport or side). Placeholder rows sit
  at `target[local]/module[0]/dport[0]` with an empty side.
- **Path selection** (`selector.go`):
  - no path, or `/interfaces`, selects everything;
  - `…/telemetry`, `…/event-log` and `…/firmware` select one kind; a path stopping at `dport` or `side` selects
    telemetry;
  - `interface[name]` (including comma lists), `target[target]`, `module[module]`, `dport[id]` and `side[side]` narrow
    it;
  - elements may be left out but not reordered; `dport`/`side` before `event-log`/`firmware`, any unknown element and
    the revision-1 shapes return `InvalidArgument`;
  - `interface[port_id]` (`ports.go`) is resolved to `name` before any parser runs, in Get, Subscribe and Set alike;
    with both keys they must agree or the request gets `InvalidArgument`;
  - `*` or a missing key matches all;
  - several paths give their union;
  - a path continuing below the kind selects only those leaves (keyed leaves by key or all; for event logs,
    `entry[uid=N]/<leaf>`); several paths on one record give the union of their leaves.
- **Timestamps:** a telemetry notification carries the sample's collection time (`UpdatedAt`), so a client can
  de-duplicate on it. Event-log and firmware notifications carry the time they were sent.
- **STREAM** (`subscribe.go`): a snapshot of what each path selects, a sync, then per subscription mode:
  - SAMPLE: everything selected every tick. The tick is the smallest `sample_interval` among SAMPLE subscriptions.
  - ON_CHANGE (event-log, firmware): pushed when the store's `Changed()` channel closes; each stream reads from its own
    sequence position, so every stream gets each new entry or changed reading once. ON_CHANGE on a path reaching
    telemetry (including a path with no kind) is `InvalidArgument`.
  - TARGET_DEFINED (the default): telemetry SAMPLE, event-log and firmware ON_CHANGE.
  - `updates_only` skips the initial snapshot (ONCE and POLL too); `heartbeat_interval` re-sends only the
    subscriptions that set it (their ON_CHANGE snapshot; for a sampled one, it resets the `suppress_redundant`
    filter), at the smallest interval any of them asked for.
  - `suppress_redundant` is stream-wide (any subscription turns it on for all; a known gap, the spec makes it per
    subscription). Under SAMPLE it drops telemetry leaves unchanged since last sent, and sends each event-log entry
    and firmware change once.
- **Get-only views** (`link-state`, `jobs`, `schedules`, `state-store`, `system`, `firmware-images`) are matched by
  path element before telemetry selection, and are never sent on Subscribe. Each job carries `disruptive` (bool), set
  from the flag that restricts its tasks to `debug` interfaces, and `origin` (`operator`, or `automatic` for the
  `onboard` jobs a managed collector starts itself).
- **Firmware readings** carry `uncommitted` (bool) when both `operational` and `administrative` are known.
- **Shutdown** (`Server.Shutdown`, called by `main.go` on SIGTERM before `GracefulStop`): every open STREAM and POLL
  subscription ends with `Unavailable`, so a connected client never holds shutdown open. Clients reconnect. In-flight
  Gets and Sets get `stop-timeout` (10 s) before the server stops hard.
- **Module access** (`moduleaccess.go`, for interactive register access) is the exception: a Get on
  `…/target/module/cmis[page][address][length]` (or `[unit=page]`) reads the module's registers, local or the far-end
  module `module[module=M]` of `target[remote]` (a `dport` key is rejected), and a
  Get on `interface[name]/esd-diagnostic` runs the self ESD detection. Both run as user jobs on the interface's worker,
  so the Get waits for it. A Set on `…/cmis[page][address]` writes (`bytes_val`, or a hex `string_val`); a write is
  disruptive, so it runs only on an interface in `debug` and fails as blocked otherwise. Bank 0 only.
- **Set handles one action per request,** returning on the first recognised one:
  - `telemetry/clear-counters` (keys `interface`/`target`/`module`/`dport`/`side`);
  - `event-log/clear` (asynchronous job) and `event-log/sync-time` (keys `interface`/`target`/`module`; `dport` or
    `side` is `InvalidArgument`);
  - `rating-score-mask` (bool; keys `interface`/`target`/`module`/`dport`, no `side`), answering with `links[count]`;
  - `<routine>/run`: `telemetry`, `event-log`, `time-sync`, `auto-shutdown` or `firmware` (`firmware/run` is the
    re-read, not an update);
  - `firmware/update` (JSON `{"image":"<sha256>","run","commit","force"}`), `firmware/run-image` and
    `firmware/commit` (keys `interface`/`target`/`module`; `target[local]` is module 0 only; `dport` or `side` is
    `InvalidArgument`). Parsed before `<routine>/run`. Run or commit makes the job disruptive;
  - `operation-mode`;
  - `auto-shutdown/desired` (string `enabled`/`disabled`, the interface's desired value; the YANG leaf
    `interface/auto-shutdown/desired`, beside the `auto-shutdown/run` routine action);
  - `schedules/schedule[name]/enabled`;
  - `jobs/job[id]/cancel`.
  - Asynchronous actions answer with `job[id][links]`; poll `jobs/job[id]` for per-interface results.

## Changing the contract

- **Renaming or retyping a leaf or key is a breaking change:**
  - clients decode these shapes (`zfctl`, and any subscriber outside this repo);
  - the Telegraf Starlark processors and the Grafana dashboards key on them.
- **Tests:**
  - `server_test.go`: a fake `Actioner`, Set and Get views;
  - `paths_test.go`;
  - `selector_test.go`: path selection, plus Subscribe over an in-memory gRPC connection (`bufconn`);
  - `subscribe_test.go`: ON_CHANGE delivery to several streams, `updates_only`, heartbeats, TARGET_DEFINED, leaf
    selection.
