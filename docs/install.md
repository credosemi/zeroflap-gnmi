# Installing zf-gnmi on a switch

Build the release tarball on your machine and copy it to the switch:

```bash
make dist                                        # dist/zf-gnmi-<version>-linux-amd64.tar.gz (GOARCH=arm64 for ARM)
scp dist/zf-gnmi-*-linux-amd64.tar.gz admin@switch:
```

It holds `zf-gnmi`, `zfctl`, the systemd unit `zf-gnmi.service`, the EOS `run.sh` and a commented `config.yaml`. Then
follow the section for your switch's operating system. Every install ends the same way:
[check it's working](#check-its-working), then bring the interfaces up through their
[operation modes](../README.md#bring-up-operation-modes).

## Where files live

zf-gnmi keeps everything it owns in a **`zf-gnmi-data/` folder in its working directory**, and creates it on first
start:

| File | Purpose |
| --- | --- |
| `zf-gnmi-data/config.yaml` | Settings. Optional: with no file, the compiled defaults apply. See [Changing settings](#changing-settings). |
| `zf-gnmi-data/state.db` | Interface operation modes, auto-shutdown settings, event-log cursors and the serials of onboarded modules, so a restart resumes where it left off. Deleting it (while stopped) returns every interface to its default mode, re-reads event logs from the start and, with `managed` on, onboards every module again (clearing its counters). |
| `zf-gnmi-data/server.crt`, `server.key` | Optional TLS key pair, if you keep it here (paths in `config.yaml` are relative to this folder). |
| `zf-gnmi-data/firmware/` | Firmware images uploaded for [firmware updates](firmware.md). |

**Always start zf-gnmi from its install directory.** Started from anywhere else it silently runs on compiled
defaults. Startup logs which config file it loaded, or which path it expected. Copy the folder to move a switch's
configuration to another switch.

The single-instance lock is `/var/lock/zf-gnmi.pid`; a second copy exits with `another zf-gnmi is already
running`.

## Cumulus and SONiC (systemd)

```bash
# On the switch
tar -xzf zf-gnmi-*-linux-amd64.tar.gz && cd zf-gnmi-*-linux-amd64
sudo install -D -m 755 zf-gnmi /opt/zf-gnmi/zf-gnmi
sudo install -m 755 zfctl /usr/local/bin/zfctl
sudo install -m 644 zf-gnmi.service /etc/systemd/system/
sudo systemctl daemon-reload && sudo systemctl enable --now zf-gnmi
journalctl -u zf-gnmi -f
```

- **Port.** Cumulus and SONiC can run their own native gNMI server on `:9339` (on SONiC it usually is). If it's
  in use, set `listen: :9340` (or any free port) before enabling the service; see
  [Changing settings](#changing-settings). On Cumulus, if NVIDIA's gNMI server is enabled
  (`nv show system gnmi-server`), use another port even when 9339 looks free: whichever starts first at boot gets it.
- **Management VRF (Cumulus).** If the switch is managed through `mgmt`, run the daemon inside it so clients can reach
  it (and, with [dial-out](dialout.md), so it can reach the tunnel server): set
  `ExecStart=/usr/bin/ip vrf exec mgmt /opt/zf-gnmi/zf-gnmi` in `/etc/systemd/system/zf-gnmi.service`. Run `zfctl` on
  the switch the same way (`sudo ip vrf exec mgmt zfctl ...`).
- **Another directory.** The unit runs zf-gnmi from `/opt/zf-gnmi`. To install elsewhere, replace every
  `/opt/zf-gnmi` in the unit.
- **Root.** The service runs as root so it can reach the module registers.

**Upgrading:** run the first four lines again with the new tarball, then `sudo systemctl restart zf-gnmi`. Settings
and state in `zf-gnmi-data/` are kept.

## Arista EOS (ProcMgr)

EOS has no systemd, and only `/mnt/flash` survives a reboot. Run zf-gnmi as an EOS `daemon`, which starts it at
boot and restarts it if it exits:

```bash
# bash on the switch
tar -xzf zf-gnmi-*-linux-amd64.tar.gz && cd zf-gnmi-*-linux-amd64
sudo install -D -m 755 zf-gnmi /mnt/flash/zf-gnmi/zf-gnmi
sudo install -m 755 run.sh /mnt/flash/zf-gnmi/run.sh
```

```text
! EOS CLI
configure
daemon zf-gnmi
   exec /mnt/flash/zf-gnmi/run.sh
   no shutdown
end
write memory
```

- **Port.** EOS can run its own native gNMI server on `:9339`. If it's in use, set `listen: :9340` (or any free
  port) before `no shutdown`; see [Changing settings](#changing-settings), with `/mnt/flash/zf-gnmi` in place of
  `/opt/zf-gnmi`.
- `run.sh` changes to its own folder and starts zf-gnmi, because ProcMgr doesn't set a working directory. If
  management is in a VRF, edit its last line as its comments describe.
- Logs go to `/var/log/agents/zf-gnmi-<pid>`. `show daemon zf-gnmi` shows its status; `shutdown` / `no shutdown`
  under `daemon zf-gnmi` stops and starts it.
- Modular chassis: set `eos-linecard: <n>`.

**Upgrading:** `shutdown` under `daemon zf-gnmi`, install the new `zf-gnmi` as above, then `no shutdown`.

## Changing settings

zf-gnmi runs on compiled defaults until you give it a `config.yaml`. Start from the commented one in the tarball,
which lists every setting:

```bash
sudo install -D -m 644 config.yaml /opt/zf-gnmi/zf-gnmi-data/config.yaml
# edit it, then check it before (re)starting:
cd /opt/zf-gnmi && sudo ./zf-gnmi -check-config
sudo systemctl restart zf-gnmi
```

The file must be owned by root and not group- or world-writable, which `install` takes care of. Settings are read at
startup only. Every setting is described in [Configuration](configuration.md).

## TLS

Plaintext gNMI is the default. To enable TLS, put a certificate and key in `zf-gnmi-data/` and name them in
`config.yaml`:

```yaml
tls-cert: server.crt
tls-key: server.key
```

The certificate must name the address clients dial, for example:

```bash
openssl req -x509 -newkey rsa:2048 -nodes -days 825 -subj "/CN=10.0.0.11" \
  -addext "subjectAltName=IP:10.0.0.11" -keyout server.key -out server.crt
```

The server only presents its certificate; it doesn't ask clients for one. Each client decides how far to trust it, and
`zfctl` and the monitoring stack (options on the switch's line in `switches.conf`, see
[Monitoring stack](monitoring.md#pointing-it-at-your-switches)) offer the same choices:

| To | `zfctl` | `switches.conf` |
| --- | --- | --- |
| Verify against a CA, or against the server's own self-signed certificate | `--tls-ca server.crt` | `ca=certs/server.crt` |
| Verify a certificate that names a different host than the one dialed (a hostname while you dial the IP) | `--tls-server-name NAME` | `server-name=NAME` |
| Verify against the system's trusted CAs (a certificate from a public CA) | `--tls` | `tls` |
| Encrypt without verifying | `--tls-skip-verify` | `skip-verify` |

Prefer verifying. A self-signed certificate is its own CA, so copying the switch's `server.crt` to the client and
passing it as the CA is enough. Skipping verification still encrypts the connection, but it accepts whatever answers at
that address, so it doesn't protect against a server being impersonated.

```bash
zfctl --addr 10.0.0.11:9339 --tls-ca server.crt state
```

### Dial-out client certificates

For [dial-out](dialout.md) in mutual TLS, sign a client certificate per switch with a CA the tunnel server trusts,
with the `clientAuth` extended key usage:

```bash
openssl req -new -newkey rsa:2048 -nodes -subj "/CN=leaf1" -keyout tunnel-client.key -out tunnel-client.csr
openssl x509 -req -in tunnel-client.csr -CA tunnel-ca.crt -CAkey tunnel-ca.key -CAcreateserial -days 825 \
  -extfile <(printf "extendedKeyUsage=clientAuth") -out tunnel-client.crt
```

Put `tunnel-client.crt`, `tunnel-client.key` and `tunnel-ca.crt` (the CA that signed the tunnel server's certificate)
in `zf-gnmi-data/` and name them in `dial-out-cert`, `dial-out-key` and `dial-out-ca`.

## Check it's working

```bash
zfctl --addr switch:9339 state        # every cage's interface in staging, ONBOARD done once onboarded
zfctl --addr switch:9339 jobs         # one automatic onboard job per module
```

With `managed: false`, every interface is listed as `provisioning` instead: bring the interfaces up yourself, see
[Bring-up: operation modes](../README.md#bring-up-operation-modes).
