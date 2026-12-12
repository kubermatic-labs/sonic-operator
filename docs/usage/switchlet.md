# Switchlet mode

In switchlet mode the agent on the switch fetches its configuration from
kube-apiserver, the way a kubelet does, instead of waiting for the manager to
push it over gRPC. The manager opens no connection to such a switch. The
design is in `docs/design/target-architecture-revised.md`, "The switchlet".
Switchlet mode is off by default: the agent flag `--switchlet` and the
Switch field `spec.configDelivery: Switchlet` both have to be set.

## Requirements

- Enrollment (`docs/usage/provisioning.md`, "Enrollment"): the ZTP script
  writes `/etc/sonic-operator/enrollment/bootstrap.json` and the switch
  redeems its join token for a client certificate.
- The CSR approver (`config/switch-access`) running as its own Deployment
  and ServiceAccount. It approves the certificate and creates the per-switch
  Role, RoleBinding and Lease.
- The agent with `--switchconfig-transactions` and the rollback watchdog.
  Every generation goes through the transaction engine.

## The Switch

```yaml
apiVersion: sonic.k8c.io/v1alpha1
kind: Switch
metadata:
  name: leaf-01
spec:
  macAddress: "aa:bb:cc:00:00:01"
  serialNumber: "ABC1234567"
  provisioningGeneration: 1
  configDelivery: Switchlet   # default Push
```

For a `Switchlet` switch the manager:

- never dials the agent. The shared client refuses with `ErrSwitchlet`,
  whatever controller asks for it;
- skips SwitchConfig delivery. It still compiles the SwitchConfig and copies
  `status.appliedGeneration` into the Switch status;
- sets the `SwitchletConnected` condition from the switch's Lease:

  | Reason | Meaning |
  |--------|---------|
  | `LeaseRenewed` | The switchlet renewed its Lease within the lease duration. |
  | `LeaseMissing` | The Lease does not exist or cannot be read. The switch has not enrolled yet. |
  | `LeaseNeverRenewed` | The approver created the Lease, but the switchlet has not renewed it yet. |
  | `LeaseExpired` | The switchlet is down or cannot reach kube-apiserver. It keeps its last applied configuration. |
  | `CertificateExpired` | The client certificate expired. Set `spec.enrollment.reopenWindow` to a new value so that the switch re-enrolls with its existing key. |

The manager reads Leases in `sonic-switches` with the Role from
`config/switch-access/access_role.yaml`.

Per-kind objects (`SwitchVRF` and so on) are still written by dialing the
switch. Do not combine them with a `Switchlet` switch. The push path is
unchanged for every other switch.

## The agent

```sh
agent --switchlet --switchconfig-transactions \
  --transaction-journal-dir=... --network-journal-dir=... \
  --write-ceiling=base,network \
  --switchlet-serial-number=ABC1234567
```

| Flag | Default | Meaning |
|------|---------|---------|
| `--switchlet` | `false` | Run as switchlet. The gRPC `ApplySwitchConfig` is then refused with `FailedPrecondition`. Without `--tls-cert-file` no gRPC server is started. |
| `--switchlet-bootstrap-file` | `/etc/sonic-operator/enrollment/bootstrap.json` | Bootstrap written by the ZTP script. Must be mode `0600`. |
| `--switchlet-credentials-dir` | `/var/lib/sonic-operator/switchlet` | Directory (mode `0700`, created by the operator) for the switch's private key and certificate. |
| `--switchlet-serial-number` | | Serial number the join token is bound to. |
| `--switchlet-mac-address` | | MAC address the join token is bound to. If empty, it is read from `--switchlet-mac-address-file`. |
| `--switchlet-mac-address-file` | `/sys/class/net/eth0/address` | File holding the MAC address. |
| `--switchlet-renew-certificate` | `true` | Rotate the certificate through the CSR API. |

The write ceiling, the per-kind gates and observe-only mode apply to
switchlet generations exactly as they apply to gRPC requests.

### What it does

1. **Enrollment.** If the credential directory holds no valid certificate
   for the bootstrap's identity, the switchlet generates an ECDSA P-256 key
   in `client.pem` (mode `0600`). It sends a request for that key with the
   join token to `POST /enroll` and polls for the certificate. The key never
   leaves the switch.
2. **Watch.** An informer watches
   `switchconfigs.sonic.k8c.io` in `sonic-switches` with the field selector
   `metadata.name=<switch>`. This is all the per-switch Role allows. A
   deleted SwitchConfig is not an instruction to remove configuration.
3. **Apply.** Each new generation is translated into the same delivery the
   gRPC path receives and is applied through the same handler and transaction
   engine: snapshot, journal, arm, apply, verify, confirm, persist, report.
   Before it applies a generation, the switchlet reads the SwitchConfig
   again over a new connection. If kube-apiserver cannot be reached, the
   generation is not started.
4. **Confirm.** The engine confirms a generation by writing
   `status.attemptedGeneration` with a UID precondition, over a new TLS
   connection. The write must succeed before the deadline. If the applied
   configuration broke the switch's path to kube-apiserver or its
   credentials, the write fails, and the engine (or the watchdog, if the
   agent dies) rolls the generation back and latches it. The watchdog and
   the latch are unchanged.
5. **Report.** The switchlet patches `status` only when it differs. It sets
   `appliedGeneration`, `failedGeneration`, the `Configured`, `Running` and
   `Persisted` conditions, `supportedSchemaVersions` and `driver` (name,
   version, capabilities).
6. **Heartbeat.** The switchlet renews the Lease `sonic-switches/<switch>`
   every 10 seconds (GET, then update; 40-second duration). It records the
   certificate expiry in the annotation
   `sonic.k8c.io/client-certificate-not-after`.
7. **Offline.** If kube-apiserver cannot be reached, the switch keeps the
   last applied generation and retries with backoff (2 seconds to 5
   minutes). It never reverts a confirmed configuration because the API is
   unreachable.
8. **Rotation.** At two thirds of the certificate's lifetime (from its
   notBefore and notAfter), the switchlet creates a
   `CertificateSigningRequest` under a fixed name derived from its identity,
   for a new key. See [Known gaps](#known-gaps). After expiry it re-enrolls
   through the bootstrap with its existing key once an operator reopens the
   window.

### What it applies

Schema version 1, these sections only:

- `portChannels` (without `vlans`)
- `vrfs`
- `l3Interfaces`
- `staticRoutes`
- `bgp`
- `bgpPeers` (without `passwordSecretKey`)

A generation with any other section (`system`, `management`, `breakouts`,
`ports`, `vlans`, `vxlan`, `evpnPeers`, `mlag`, `aclTables`, `qos`,
`buffers`) is refused as a whole with reason `NotSupportedBySwitchlet`, and
nothing of it is applied. Records carry owner IDs derived from the kind and
key (`switchlet-<hash>`). Every delivered kind the switchlet does not write
is claimed as a kind, so a switchlet generation never deletes configuration
of such a kind.

A switch whose journals hold records written by the manager's push delivery
is refused with reason `PushDeliveryState`. Moving a pushed switch to
switchlet mode is not supported yet: reprovision it.

Referenced Secret keys are read from the switch's own Secret
`sonic-switches/<switch>`. A missing key is reported as `SecretMissing`.

## Known gaps

- **Renewal cannot be collected.** The per-switch grant lets the switch
  group create CertificateSigningRequests but not read them, so the switch
  cannot fetch its renewed certificate. The switchlet logs
  `ErrRenewalUnreadable`, keeps its current certificate and retries hourly.
  When the certificate expires, the Switch reports `CertificateExpired`, and
  an operator reopens the window. The switch needs `get` on its own renewal
  request, by name, before rotation works end to end.
- The key is a file. A TPM-backed key is not implemented.
- OpenTelemetry tracing is not implemented.
