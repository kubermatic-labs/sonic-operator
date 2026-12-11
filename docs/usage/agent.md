# Switch agent

The switch agent runs on the switch and exposes device, interface and
configuration operations over gRPC. The controller manager connects to the
agent to observe device state and, when writes are enabled, to apply
configuration.

## Binaries

- `cmd/agent/main.go`: gRPC server deployed on the switch.
- `cmd/agent_cli/main.go`: CLI client for the agent API, useful for diagnostics.

## Capabilities

- Get device info (MAC address, HWSKU, SONiC OS version).
- List ports and interfaces.
- Get interface state and set interface admin state.
- Get neighbor info, when available.
- Observe and, when enabled, configure VLANs, port breakout, network resources,
  FRR mode migration, ACL/QoS and redundancy features. See the respective
  usage pages.

The agent uses SONiC Redis (CONFIG_DB, APPL_DB) as its data source for switch
state.

## Flags

| Flag | Default | Description |
| --- | --- | --- |
| `--port` | `50051` | gRPC server port. |
| `--bind-address` | `127.0.0.1` | gRPC server bind address. |
| `--redis-addr` | `127.0.0.1:6379` | SONiC Redis address. |
| `--tls-cert-file` | | Required PEM server certificate file. |
| `--tls-key-file` | | Required PEM server private key file. |
| `--tls-client-ca-file` | | Required PEM CA bundle trusted to issue client certificates. |
| `--read-only` | `true` | Serve only read RPCs; writes, streaming and unknown RPCs are rejected. Every write feature also needs `--read-only=false` plus its own `--allow-*` flag. |
| `--allow-authoritative-vlans` | `false` | Allow authoritative VLAN reconciliation and ownership release. |
| `--vlan-authority-journal-dir` | | Persistent, root-only VLAN authority journal directory. Required for authoritative writes. |
| `--allow-breakout` | `false` | Allow port breakout reconciliation. |
| `--breakout-journal-dir` | | Private, persistent, absolute breakout journal directory. Required for breakout writes. |
| `--allow-network-config` | `false` | Allow network configuration. |
| `--allow-frr-migration` | `false` | Allow FRR migration. Requires network configuration. |
| `--allow-traffic-policy` | `false` | Allow ACL and QoS configuration. Requires network configuration. |
| `--allow-redundancy` | `false` | Allow MLAG and EVPN/VXLAN configuration. Requires network configuration. |
| `--network-journal-dir` | | Private, persistent, absolute network journal directory. Required for network writes and for all cooperating writers after first use. |
| `--switchconfig-transactions` | `false` | Apply SwitchConfig generations through the transaction engine (see below). Requires `--transaction-journal-dir` and `--network-journal-dir`. |
| `--transaction-journal-dir` | | Private (0700), persistent, absolute transaction journal directory, separate from the other journals. Required with `--switchconfig-transactions`. |
| `--transaction-deadline` | `60s` | Commit-confirm deadline of a SwitchConfig generation, on the boot-relative clock. |

The agent requires mTLS. The controller connects using the
`SONIC_AGENT_TLS_CERT_FILE`, `SONIC_AGENT_TLS_KEY_FILE`,
`SONIC_AGENT_TLS_CA_FILE` and optional `SONIC_AGENT_TLS_SERVER_NAME` settings.

Keep journal directories across agent restarts. They are used to recover
interrupted operations and to track ownership; never delete them to force
recovery.

## Transactions

With `--switchconfig-transactions`, every SwitchConfig generation runs
through one sequence: snapshot of the table groups it writes (CONFIG_DB and
the network journal), an fsynced journal entry, apply, verify, confirm,
persist and report.

- **Commit-confirm.** The agent answers the first delivery of a generation
  with status `CONFIRMATION_REQUIRED` (301). The controller confirms it by
  sending the same generation again over a new connection. Without that
  confirmation before the deadline, the agent restores the snapshot. A change
  that cuts the management path is therefore rolled back.
- **Writes are frozen** while a generation is in flight: network, VLAN and
  breakout writes outside it are refused until it is confirmed or rolled
  back.
- **Crash recovery.** On start, a journal entry that never reached persist
  is rolled back and counted as an attempt. Writes are refused until this
  recovery has completed.
- **Failed-generation latch.** A generation that is rolled back, or that the
  agent restarted on twice, is answered with `ROLLED_BACK` (302). The
  controller records it in `status.failedGeneration` and neither side tries
  it again until the generation changes.

The deadline timer runs inside the agent. The independent rollback watchdog
that also covers a hung agent is separate work.
