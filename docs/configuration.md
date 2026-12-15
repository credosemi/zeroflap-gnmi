# Configuration

Settings are `key: value` lines in `zf-gnmi-data/config.yaml`, in the directory zf-gnmi starts from (see
[Where files live](install.md#where-files-live)). Start from
[`deploy/zf-gnmi-data/config.yaml`](../deploy/zf-gnmi-data/config.yaml) (`config.yaml` in the release
tarball); with no file, the compiled defaults apply.

- Settings are read at startup only: edit the file and restart.
- A malformed file or an unknown key stops startup. `zf-gnmi -check-config` validates the file (and the TLS and
  dial-out files it names) without starting.
- There are no command-line options for operators.

| Key | Default | Description |
| --- | --- | --- |
| `listen` | `:9339` | gNMI bind address. Use another port (e.g. `:9340`) if the switch's own gNMI server holds `:9339`. `""` turns dial-in off (only with `dial-out` set) |
| `tls-cert`, `tls-key` | — | Enable TLS (paths relative to `zf-gnmi-data/`); see [TLS](install.md#tls) |
| `dial-out` | — | Tunnel servers to dial out to, `host:port` (a list); empty = dial-out off. See [Dial-out](dialout.md) |
| `dial-out-target-id` | hostname | Target ID registered with the tunnel servers; must be unique per server |
| `dial-out-ca` | — | CA verifying the tunnel servers (TLS) |
| `dial-out-cert`, `dial-out-key` | — | Client certificate and key presented to the tunnel servers (mutual TLS; needs `dial-out-ca`) |
| `dial-out-insecure` | `false` | Plaintext to the tunnel servers, instead of the files |
| `dial-out-keepalive` | `5m` | Keepalive ping interval on the dial-out connections (at least `10s`) |
| `platform` | `auto` | `auto`, `cumulus`, `eos`, `sonic` |
| `access` | `auto` | Cumulus/SONiC register path: `auto`, `sysfs`, `mlxreg`, `sonic` |
| `eos-linecard` | — | EOS modular chassis linecard number |
| `module-range` | `0-63` | Cage indexes to manage |
| `target` | `Local,Remote` | Link ends to collect |
| `sides` | `Media,Host` | SerDes sides to collect |
| `dports` | per module | Force a datapath list instead of deriving it from the module |
| `managed` | `true` | [Onboard](zfctl.md#onboarding) each new module and start interfaces nobody has set in `staging`. `false` starts them in `provisioning` and onboards nothing |
| `onboard-far-end` | `true` | Onboarding also clears the far ends (when `targets` has `Remote`). Set `false` on one switch of a switch-to-switch link, so only the other clears it |
| `poll-interval` | `15s` | Telemetry schedule |
| `event-log-interval` | `10m` | Event-log capture schedule; `0` disables |
| `time-sync-interval` | `1h` | Module clock sync schedule; `0` disables |
| `auto-shutdown-interval` | `5m` | Auto-shutdown check schedule; `0` disables the periodic check (`zfctl asd enable`/`disable` still apply) |
| `auto-shutdown-default` | `disabled` | Desired auto-shutdown for interfaces nobody has set: `enabled` or `disabled`. See [Auto-shutdown](zfctl.md#auto-shutdown) |
| `probe-interval` | `30s` | How often each module's identity is re-checked (bounds how long a module swap goes unnoticed) |
| `presence-interval` | `2s` | Cumulus sysfs: poll cage presence and link flaps to re-check identity sooner; `0` disables |
| `concurrency` | `32` | Max modules in a register transaction at once, daemon-wide |
| `attempts` | `3` | Retries per CDB command |
| `op-timeout` | `15s` | Timeout per register operation |
| `state-file` | `state.db` | State store, relative to `zf-gnmi-data/` |
| `lock-file` | `/var/lock/zf-gnmi.pid` | Single-instance lock |
| `log-level` | `info` | `debug`, `info`, `warn`, `error` |
| `log-format` | `text` | `text` or `json` (for log shipping) |
| `firmware-concurrency` | `4` | Max modules updating firmware at once |
| `firmware-cache-size` | `64MiB` | Bound on the uploaded-image cache in `zf-gnmi-data/firmware/`; least recently used images are evicted |
| `firmware-password` | `0x00001011` | CDB host password, sent before firmware commands to modules below CMIS 5.0 and before auto-shutdown writes to telemetry 1.x modules |
| `sonic-firmware-port-toggle` | `true` | SONiC: admin-toggle a module's ports after a firmware run so xcvrd brings it back |
| `sonic-firmware-pause-dom` | `true` | SONiC: set `dom_polling` disabled on a module's ports during a firmware download |
| `cumulus-firmware-commit-before-reset` | `true` | Cumulus: when a module stays in low power after a firmware run, commit and reset it (verified, rolled back on failure) |
| `mst-dev`, `mlxreg-bin` | auto, `mlxreg` | Cumulus `mlxreg` path overrides |
| `sonic-python` | `python3` | SONiC interpreter with `sonic_platform` |
| `eos-cli` | `FastCli` | EOS CLI used to read module identity |

The firmware settings are described in [Updating firmware](firmware.md).

## Logging

Logs go to stderr (journald under systemd, `/var/log/agents/` on EOS). At `info` the daemon logs lifecycle events and a
one-minute collection summary; `debug` traces discovery and every routine.
