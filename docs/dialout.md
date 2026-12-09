# Dial-out

By default collectors dial in to zf-gnmi on `:9339`. With dial-out, zf-gnmi connects out instead, to a **tunnel
server**, and collectors reach the switch through it. Use it when a collector can't reach the switch directly: the
switch is behind NAT or a one-way firewall, or no listening port is allowed on it. It also means switches announce
themselves, so a collector needs no list of switch addresses.

zf-gnmi follows the OpenConfig standard for this, the
[gRPC tunnel](https://github.com/openconfig/reference/blob/master/rpc/gnmi/gnmignoissh-dialout-grpctunnel.md)
([`openconfig/grpctunnel`](https://github.com/openconfig/grpctunnel)), which switch vendors and collectors such as
gnmic also support.

```
zf-gnmi ──dials out──▶ tunnel server ◀── collector (the tunnel server is often built into it)
   └── :9339 dial-in, still available ◀── collector
```

## How it works

1. zf-gnmi connects to each configured tunnel server and registers one target: its **target ID** (the hostname by
   default) with type `GNMI_GNOI`.
2. A collector asks the tunnel server for a session to that target ID.
3. The tunnel server asks zf-gnmi over its connection, and zf-gnmi opens a stream back. From there it is an ordinary
   gNMI connection.

Everything works over it: `Get`, `Set`, `Subscribe` and gNOI `File` (firmware images). Subscriptions are still chosen
by the collector. zf-gnmi echoes the gNMI prefix `target` in every response ([gNMI reference](gnmi.md)), so a collector
can tell switches apart.

If a tunnel server is unreachable or goes away, zf-gnmi keeps retrying (every 1 s, backing off to 1 min). Dial-in keeps
working alongside dial-out unless you turn it off.

## What you run

A tunnel server. zf-gnmi doesn't ship one. Use one that implements `openconfig/grpctunnel`:

- **gnmic**, which has one built in ([tunnel server](https://gnmic.openconfig.net/user_guide/tunnel_server/));
- `openconfig/grpctunnel`'s own `server` binary, if your collector connects through it as a tunnel client;
- or your collector's own, built with the `openconfig/grpctunnel` Go packages.

The server must accept target type `GNMI_GNOI`. Target IDs must be unique per tunnel server: a second switch
registering an ID already in use is refused and keeps retrying.

### Example: gnmic to Prometheus

A sketch of a gnmic config that collects what the bundled Telegraf stack does, from every zf-gnmi switch that
registers:

```yaml
insecure: true          # zf-gnmi's own gNMI TLS is off; see "Two layers of TLS"
encoding: proto

subscriptions:
  telemetry:
    paths: ["credo:/interfaces/interface/target/module/dport/side/telemetry"]
    mode: stream
    stream-mode: sample
    sample-interval: 15s
  module-events:
    paths:
      - "credo:/interfaces/interface/target/module/event-log"
      - "credo:/interfaces/interface/target/module/firmware"
    mode: stream
    stream-mode: on-change

tunnel-server:
  address: ":57401"
  tls:                  # mutual TLS: with a ca-file, client certificates are required and verified
    ca-file: tunnel-ca.crt
    cert-file: tunnel-server.crt
    key-file: tunnel-server.key
  targets:
    - id: .*
      type: GNMI_GNOI
      config:
        subscriptions: [telemetry, module-events]

outputs:
  prom:
    type: prometheus
    listen: ":9804"
```

```bash
gnmic --config gnmic.yaml --use-tunnel-server subscribe
```

The bundled monitoring stack ([Monitoring stack](monitoring.md)) stays on dial-in: Telegraf's gNMI input can't use a
tunnel server. Its dashboards expect Telegraf's metric names, so a gnmic pipeline needs its own.

## Configuring zf-gnmi

In `zf-gnmi-data/config.yaml` ([Configuration](configuration.md)):

```yaml
dial-out: ["tunnel.example.net:57401"]   # one or more tunnel servers
dial-out-target-id: leaf1                # default: the hostname
dial-out-ca: tunnel-ca.crt               # verifies the tunnel server
dial-out-cert: tunnel-client.crt         # this switch's client certificate (mutual TLS)
dial-out-key: tunnel-client.key
```

Relative paths are in `zf-gnmi-data/`. Each server in the list gets its own connection, and one being down doesn't
affect the others. `zf-gnmi -check-config` loads the certificate files without connecting.

To turn dial-in off, so the switch listens on no port at all, add `listen: ""`. This is only allowed with dial-out on.

### Security modes

The mode follows from which files are set:

| Set | Mode | |
| --- | --- | --- |
| `dial-out-ca`, `dial-out-cert`, `dial-out-key` | Mutual TLS | **Recommended.** zf-gnmi verifies the tunnel server, and the server verifies the switch |
| `dial-out-ca` | TLS | zf-gnmi verifies the server, but any client that can reach the server can register |
| `dial-out-insecure: true` | Plaintext | For labs. Must be set explicitly; a dial-out with no CA is otherwise a config error |

- **Certificates per switch.** Give every switch its own client certificate, signed by one private CA that the tunnel
  server trusts. A shared key copied to every switch can't be revoked for one switch.
- **Usage flags.** A client certificate needs the `clientAuth` extended key usage (see [TLS](install.md#tls)). The
  tunnel server's certificate must name the address zf-gnmi dials.
- **Target IDs aren't tied to certificates.** The tunnel protocol doesn't check that a switch's certificate matches
  the target ID it registers, so any switch with a valid certificate could claim another's ID. Where that matters,
  check it in your tunnel server.
- `dial-out-keepalive` (default `5m`) is how often zf-gnmi pings over an idle connection, so it notices a NAT or
  firewall dropping the connection. Pinging more often than the tunnel server allows gets the connection closed (gRPC
  servers allow once every 5 min by default).

### Two layers of TLS

The tunnel carries zf-gnmi's gNMI connection unchanged, so there are two independent layers:

- **The tunnel:** switch to tunnel server, set by the `dial-out-*` settings above.
- **gNMI itself:** collector to zf-gnmi, end to end through the tunnel, set by `tls-cert` and `tls-key` exactly as for
  dial-in ([TLS](install.md#tls)). With it on, the collector verifies zf-gnmi's certificate as usual; the tunnel
  server sees only encrypted bytes.

## Management VRF

The connection to the tunnel server leaves from wherever zf-gnmi runs. If the switch is managed through a management
VRF, run zf-gnmi inside it as for dial-in ([Installing](install.md)), or it won't reach the tunnel server.
