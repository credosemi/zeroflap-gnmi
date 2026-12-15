# Monitoring stack

[`deploy/monitoring/`](../deploy/monitoring/) is a complete reference pipeline: Telegraf subscribes to one or more
zf-gnmi servers, exposes Prometheus metrics, and Grafana renders dashboards from Prometheus. You need Docker with
Compose.

```text
zf-gnmi ──gNMI──▶ Telegraf ──/metrics──▶ Prometheus ──▶ Grafana
```

## Pointing it at your switches

List the switches in `deploy/monitoring/switches.conf`, one per line: a name for Grafana, the `host:port` zf-gnmi
listens on, and for a switch serving TLS, the same choices `zfctl` has ([TLS](install.md#tls)):

- `ca=FILE`: verify the certificate against `FILE`, a CA or the switch's own certificate, relative to
  `deploy/monitoring/` (`certs/` there is gitignored). If `zfctl --tls-ca FILE` works against the switch, this will
  too.
- `server-name=NAME`: verify against `NAME` instead of the dialed host.
- `tls`: verify against the system's trusted CAs (only needed when no other option is given).
- `skip-verify`: encrypt without verifying.

Start from the example:

```bash
cd deploy/monitoring
cp switches.conf.example switches.conf     # gitignored; edit it to list your switches
```

```text
# name     host:port         options
leaf-01    10.0.0.11:9339
leaf-02    10.0.0.12:9339    ca=certs/leaf-02.crt
leaf-03    10.0.0.13:9339    ca=certs/ca.pem    server-name=leaf-03.example.com
spine-01   10.0.0.21:9339    skip-verify
```

Each host can appear once, since the dashboards tell switches apart by host. Without a `switches.conf`, or with no
switches in it, the stack runs against the built-in simulator.

## Running it

```bash
./run.sh up                 # the switches in switches.conf, or the simulator if none are listed
./run.sh up --sim           # the simulator this time, ignoring switches.conf
./run.sh logs telegraf      # which switches Telegraf subscribed to, and any switches.conf errors
./run.sh ps | down [-v]     # -v also deletes the Prometheus and Grafana volumes
./run.sh zfctl <args>       # zfctl in a container (see below)
```

`./run.sh up` restarts Telegraf, so edits to `switches.conf` take effect on the next `up`.

| Service | URL |
| --- | --- |
| Grafana | <http://localhost:3009> |
| Prometheus | <http://localhost:9090> |
| Telegraf's metrics | <http://localhost:9273/metrics> |
| The simulated gNMI server (simulator only) | `localhost:9339` |

`./run.sh zfctl` runs `zfctl` from the stack's image, so you don't need to build it. It takes zfctl's usual
arguments and talks to the simulator unless given `--addr`. It runs in the directory you call it from, so file
arguments (`--tls-ca`, firmware images) must be under that directory; from `deploy/monitoring/`, the same `certs/`
paths as `switches.conf` work.

**Data shows up only for collecting interfaces.** A zf-gnmi with `managed: false` starts every interface in
`provisioning`, which collects nothing, so the dashboards stay empty even though Telegraf is connected. Promote the
interfaces on each such switch ([Bring-up](../README.md#bring-up-operation-modes)):

```bash
./run.sh zfctl --addr 10.0.0.11:9339 state set-mode all staging
./run.sh zfctl --addr 10.0.0.12:9339 --tls-ca certs/leaf-02.crt state set-mode all staging
```

Or run `zfctl state set-mode all staging` on the switch itself.

The simulator's interfaces are promoted for you.

## Settings

Put these in `deploy/monitoring/.env` (gitignored; Compose reads it) or export them before `./run.sh up`:

| Variable | Default | What it does |
| --- | --- | --- |
| `GRAFANA_ADMIN_PASSWORD` | `admin` | Grafana's `admin` password. Read only on Grafana's first start; to change it later, run `docker compose exec grafana grafana cli admin reset-admin-password <new>` and update `.env` to match |
| `GRAFANA_ANONYMOUS` | `true` | Let visitors view dashboards without logging in; `false` requires a login |
| `GRAFANA_PORT`, `PROMETHEUS_PORT`, `TELEGRAF_PORT`, `GNMI_PORT` | `3009`, `9090`, `9273`, `9339` | Host ports |
| `GRAFANA_BIND`, `PROMETHEUS_BIND`, `TELEGRAF_BIND`, `GNMI_BIND` | `127.0.0.1` | Address each port binds to. Set it to `0.0.0.0` to expose a service beyond this machine, and change the admin password first |
| `PROMETHEUS_RETENTION` | `35d` | How long Prometheus keeps data (`30d`, `1y`, ...). The Datacenter trends show up to a month |

Set `GRAFANA_ADMIN_PASSWORD` before the first `./run.sh up` on anything other than your own machine.

## Dashboards

The provisioned dashboards cover a datacenter overview, per-switch and per-link telemetry, a link finder that ranks
links by flags and health, link- and switch-level analytics, module event logs (device events), and telemetry events
(threshold crossings detected from consecutive samples). They are generated from code; see
[How the dashboards are built](dashboards.md) before changing one.

## What Telegraf does

[`telegraf/telegraf.conf`](../deploy/monitoring/telegraf/telegraf.conf), plus one input per switch that
[`telegraf/entrypoint.sh`](../deploy/monitoring/telegraf/entrypoint.sh) generates from `switches.conf` and
[`telegraf/gnmi-input.conf.tmpl`](../deploy/monitoring/telegraf/gnmi-input.conf.tmpl):

- One gNMI stream per switch, subscribing to telemetry (SAMPLE) and to event logs and firmware (ON_CHANGE), with the
  switch's name as the `source` label.
- The gNMI path keys become Prometheus labels (`interface`, `port_id`, `target`, `module`, `id` for the dport, `side`)
  and each leaf a metric (`credo_telemetry_snr`, …).
- Starlark processors add a `port` label and derive telemetry events and per-entry event-log series.
- Recording rules for the dashboards are in [`prometheus/rules.yml`](../deploy/monitoring/prometheus/rules.yml).

## Bring your own pipeline

To feed an existing Telegraf, copy the input block from
[`telegraf/gnmi-input.conf.tmpl`](../deploy/monitoring/telegraf/gnmi-input.conf.tmpl) once per switch, with
`addresses` and any `tls_*` settings in place of the `@SWITCH@` line. Take the processors and outputs you want from
[`telegraf/telegraf.conf`](../deploy/monitoring/telegraf/telegraf.conf); the dashboards rely on the `port` processor and
the three outputs. Any gNMI client works too; see the [gNMI reference](gnmi.md).
