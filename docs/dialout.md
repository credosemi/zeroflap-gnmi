# Dial-out

By default, collectors dial in to zf-gnmi on `:9339`. With dial-out, zf-gnmi connects out to a **tunnel server**, and
collectors reach the switch through it. Use it when a collector can't reach the switch directly (NAT, a one-way
firewall, no listening ports allowed). zf-gnmi implements the OpenConfig
[gRPC tunnel](https://github.com/openconfig/reference/blob/master/rpc/gnmi/gnmignoissh-dialout-grpctunnel.md), which
switch vendors and collectors such as gnmic also support.

```
zf-gnmi ──dials out──▶ tunnel server ◀── collector (the tunnel server is often built into it)
   └── :9339 dial-in, still available ◀── collector
```

zf-gnmi registers one **target ID** (the hostname by default) with each tunnel server, as type `GNMI_GNOI`. A collector
opens sessions to that ID through the server, and each session is an ordinary gNMI connection: `Get`, `Set`,
`Subscribe` and gNOI `File` all work. zf-gnmi echoes the request's prefix `target` in responses
([gNMI reference](gnmi.md)), so a collector can tell switches apart.

If a tunnel server is unreachable or refuses the switch, zf-gnmi retries, backing off to about a minute (30 to 90 s
with jitter). The backoff resets only after a minute connected, so a collector that starts a tunnel server per request
(gnmic's one-shot `get`) should wait at least 90 s for the switch to register.

## What you run

A tunnel server that implements [`openconfig/grpctunnel`](https://github.com/openconfig/grpctunnel), such as gnmic's
built-in [tunnel server](https://gnmic.openconfig.net/user_guide/tunnel_server/). It must accept target type
`GNMI_GNOI`. Target IDs must be unique per tunnel server: a switch registering an ID already in use is refused.

### Example: gnmic to Prometheus

Collects what the bundled Telegraf stack does, from every switch that registers:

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
  tls:                  # with a ca-file, client certificates are required (mutual TLS)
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

The bundled [monitoring stack](monitoring.md) stays on dial-in: Telegraf's gNMI input can't use a tunnel server.

## Configuring zf-gnmi

In `zf-gnmi-data/config.yaml` ([Configuration](configuration.md)):

```yaml
dial-out: ["tunnel.example.net:57401"]   # one or more tunnel servers
dial-out-target-id: leaf1                # default: the hostname
dial-out-ca: tunnel-ca.crt               # verifies the tunnel server
dial-out-cert: tunnel-client.crt         # this switch's client certificate (mutual TLS)
dial-out-key: tunnel-client.key
```

- The port is the tunnel server's choice (57401 is only gnmic's example). It must be open on the server's host,
  including its firewall or, on a switch, its control-plane ACL.
- If the switch is managed through a management VRF, run zf-gnmi inside it ([Installing](install.md)), or it can't
  reach the tunnel server.
- `listen: ""` turns dial-in off; it is only allowed with dial-out on.

### Security modes

| Set | Mode | |
| --- | --- | --- |
| `dial-out-ca`, `dial-out-cert`, `dial-out-key` | Mutual TLS | **Recommended.** Each side verifies the other |
| `dial-out-ca` | TLS | zf-gnmi verifies the server, but any client that can reach the server can register |
| `dial-out-insecure: true` | Plaintext | No encryption. Must be set explicitly |

- **The server's certificate must name the address in `dial-out`:** a DNS name, or an IP for an IP address.
- **One client certificate per switch,** with the `clientAuth` extended key usage, signed by a CA the tunnel server
  trusts ([Dial-out client certificates](install.md#dial-out-client-certificates)). A key shared by every switch
  can't be revoked for one.
- **Target IDs aren't tied to certificates.** Any switch with a valid certificate can claim another's ID; where that
  matters, check it in your tunnel server.
- **`dial-out-keepalive`** (default `5m`) detects a connection a NAT or firewall dropped. A tunnel server closes
  connections that ping more often than it allows (gRPC's default: every 5 min).

### Two layers of TLS

The `dial-out-*` settings secure the tunnel, switch to tunnel server. gNMI itself is secured end to end through the
tunnel by `tls-cert` and `tls-key`, as for dial-in ([TLS](install.md#tls)), and the tunnel server sees only encrypted
bytes.
