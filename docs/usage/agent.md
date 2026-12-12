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
| `--allow-transactions-without-watchdog` | `false` | Apply SwitchConfig generations although the independent rollback watchdog is not running. Lab use only: a crashed or hung agent then cannot roll back. |
| `--transaction-confirm-settle` | `5s` | How long after verification a confirmation is refused as too early. Capped at half the confirm window (a quarter of the deadline). |

The agent requires mTLS. The controller connects using the
`SONIC_AGENT_TLS_CERT_FILE`, `SONIC_AGENT_TLS_KEY_FILE`,
`SONIC_AGENT_TLS_CA_FILE` and optional `SONIC_AGENT_TLS_SERVER_NAME` settings.

Keep journal directories across agent restarts. They are used to recover
interrupted operations and to track ownership; never delete them to force
recovery.

## Transactions

With `--switchconfig-transactions`, every SwitchConfig generation runs
through one sequence: snapshot of the table groups it writes (CONFIG_DB, the
network journal and the saved configuration `/etc/sonic/config_db.json`),
an fsynced journal entry, apply, verify, confirm, persist and report.
Apply and verify must finish within the deadline minus the confirm window
(a quarter of the deadline).

- **Persist after confirm.** Writes inside a transaction do not save the
  configuration. It is saved once, after confirmation, so an unconfirmed
  generation does not reach `config_db.json` and does not come back after a
  reboot during the confirm window. Until then the agent reports
  `persistenceVerified=false` for every network resource, so the controller
  neither skips an unconfirmed entry as in sync nor records the generation
  as applied.
- **Snapshots hold the full CONFIG_DB.** A transaction snapshot contains the
  whole CONFIG_DB and the saved `config_db.json`, which may include secrets.
  The files are written with mode 0600 in the 0700 journal directory and
  removed when the transaction is confirmed or rolled back.

- **Commit-confirm.** The agent answers the first delivery of a generation
  with status `CONFIRMATION_REQUIRED` (301). The controller confirms it by
  sending the same generation again over a new connection. Without that
  confirmation before the deadline, the agent restores the snapshot. A change
  that cuts the management path is therefore rolled back. A confirmation
  that arrives less than `--transaction-confirm-settle` after verification
  is refused as too early, and the controller sends it again over a new
  connection, so a cut that shows a few seconds late is not confirmed. A
  cut that shows later than that is not detected. The controller sends only
  the entries that are not in sync, so after a controller restart during the
  confirm window it may send the same generation with more entries: a
  request that contains every entry of the in-flight transaction unchanged
  confirms it, and its additional entries are then applied as a new
  transaction that needs its own confirmation.
- **Rollback restores the saved configuration.** Restore puts back the
  CONFIG_DB fields the generation wrote and leaves `config_db.json` alone
  when it is unchanged since the snapshot. Only when it changed (the
  generation reached persist and then failed, or something else saved) is
  the restored running configuration saved, because the agent cannot write
  `config_db.json` directly.
- **Writes are frozen** while a generation is in flight: network, VLAN and
  breakout writes outside it are refused until it is confirmed or rolled
  back.
- **Crash recovery.** On start, a journal entry that never reached persist
  is rolled back and counted as an attempt. Writes are refused until this
  recovery has completed. A delivery request that ends while its generation
  is applied (client timeout, controller restart) is counted the same way:
  the generation is rolled back, and latched only on the second time.
- **Failed-generation latch.** A generation that is rolled back, or that the
  agent restarted on twice, is answered with `ROLLED_BACK` (302). The
  controller records it in `status.failedGeneration` and neither side tries
  it again until the generation changes. The latch holds for the generation
  number with any entry set: a later request of that generation with other
  entries, for example after a replacement object with the same content and
  a different owner, or from a controller that restarted before it saw the
  rollback, is answered `ROLLED_BACK` and applies nothing. A transaction
  that is already in flight still confirms. The crash counter and a
  confirmation use the generation with its exact entry set (the request
  digest).

### Independent rollback watchdog

The deadline timer inside the agent is backed by an independent watchdog: the
`sonic-operator-host-recovery` binary, run every 5 seconds by its own systemd
timer on the host. It is a separate artifact from the agent and is installed
and upgraded separately. When its recovery configuration
(`/etc/sonic/sonic-operator-host-recovery.json`) sets `transactionJournalDir`
(and `networkJournalDir`, the same directories the agent uses), every run is
also one pass over the transaction journal, with the same journal code and
table group drivers as the agent:

- A generation that passed its deadline on this boot without confirmation is
  restored from its snapshot and latched as failed. The watchdog waits 3
  seconds past the deadline, so a running agent rolls back first.
- An incomplete rollback is resumed.
- An entry from an earlier boot is rolled back and counted as a crash, as the
  agent does on start.
- A generation inside its deadline is left alone, also when the agent is not
  running.

After every successful pass the watchdog writes a heartbeat
(`watchdog.json`) into the transaction journal directory. The agent refuses
to apply a generation unless the heartbeat is from this boot, at most 20
seconds old and covers every table group it writes; with the watchdog's
timer stopped, apply is refused within 20 seconds.

The watchdog takes the journal lock. The agent holds it while it applies and
verifies a generation, not while the generation waits for confirmation, so a
generation that cuts the management path is rolled back also when the agent
was killed or hangs during the confirm window. An agent that hangs while it
holds the lock (inside apply or verify) blocks the watchdog until it is
killed.

An agent started while a recovery configuration is installed refuses to
start unless that configuration names exactly its own journals, including
`transactionJournalDir` when it runs with `--switchconfig-transactions`
(and therefore `--host-journal-dir` as well).

The fleet recovery layout (`FleetRecoveryConfig`) does not set
`transactionJournalDir` yet; the lab installs the watchdog with
`test/emulation/clos/install_watchdog.sh`.
