# The switchlet

The switchlet is the operator's process on each switch. It fetches the configuration of its
switch from kube-apiserver, the way a kubelet does. The manager opens no
connection to a switch. The design is in
`docs/design/target-architecture-revised.md`, "The switchlet".

## Requirements

- A cluster that meets the
  [cluster requirements](/usage/provisioning#cluster-requirements).
- Enrollment (`docs/usage/provisioning.md`, "Enrollment"): the ZTP script
  writes `/etc/sonic-operator/enrollment/bootstrap.json` and the switch
  redeems its join token for a client certificate.
- The CSR approver (`config/switch-access`) running as its own Deployment
  and ServiceAccount. It approves the certificate and the switch's
  renewals, and creates the per-switch Role, RoleBinding and Lease, and the
  ClusterRole and ClusterRoleBinding that let the switch read back its
  renewal request.
- The switchlet with `--switchconfig-transactions` and the rollback watchdog.
  Every generation goes through the transaction engine. The generated ZTP
  script can install both; see [Installing the
  switchlet](provisioning.md#installing-the-switchlet).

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
```

For every `Switch` the manager:

- compiles the SwitchConfig and copies `status.appliedGeneration` into the Switch
  status;
- sets `status.state` from the `SwitchletConnected` condition below: `Ready` while the switchlet renews its Lease,
  `Pending` while the Lease is missing or was never renewed (the switch has
  not enrolled yet), while the manager has not watched the Lease long
  enough to tell (`LeaseObserving`) and while it has never been able to read
  it (`LeaseUnreadable`), and `Failed` once the Lease lapsed, the
  certificate expired, or the manager's own reads of the Lease failed for
  longer than a lease duration (`LeaseReadFailed`). Whether a generation was applied is reported by
  the SwitchConfig and `status.appliedSwitchConfigGeneration`, not by the state;
- copies the device facts the switchlet reports into the Switch and its
  `SwitchInterface` objects, and creates those objects; see
  [Device facts](#device-facts);
- sets the `SwitchletConnected` condition from the switch's Lease:

  | Reason | Meaning |
  |--------|---------|
  | `LeaseRenewed` | The manager saw the switchlet renew its Lease within the last lease duration. |
  | `LeaseObserving` | The manager has read the Lease but not yet seen it renewed: after a manager restart or leader change, for about one renew interval (10 seconds). Status `Unknown`, state `Pending`. |
  | `LeaseMissing` | The Lease does not exist. The switch has not enrolled yet. |
  | `LeaseUnreadable` | The manager cannot read the Lease (for example `forbidden`, or a timeout) and has not read it successfully before. Status `Unknown`, state `Pending`. The message carries the error and since when, by the manager's clock, the reads fail. |
  | `LeaseNeverRenewed` | The approver created the Lease, but the switchlet has not renewed it yet. |
  | `LeaseExpired` | The manager read the Lease and saw no renewal for a whole lease duration. The switchlet is down or cannot reach kube-apiserver. It keeps its last applied configuration. |
  | `LeaseReadFailed` | The manager's own reads of the Lease have failed since before the lease duration after the last renewal it saw ran out, so it can neither confirm the switchlet connected nor see that it stopped renewing. Status `False`, state `Failed`: the switch is not reported connected, but the message names the manager's failing reads, with the error and since when, not the switch, as the cause. |
  | `CertificateExpired` | The client certificate expired. Set `spec.enrollment.reopenWindow` to a new value and run ZTP on the switch again while the window is open; see [Re-enrollment after expiry](#re-enrollment-after-expiry). |

  The switchlet writes `renewTime` from the switch's clock, which may be
  skewed against the manager's. The manager therefore never compares
  `renewTime` with its own clock. Like client-go leader election, it
  remembers the `renewTime` it read last and when, by its own clock, it saw
  it change: the switch is connected while the last change it saw is less
  than one lease duration (`leaseDurationSeconds`, 40 seconds) old. It reads
  the Lease at least every 30 seconds and again right after the Lease would
  lapse, so a lapse shows without any event, at most about one lease
  duration plus one read interval after the last renewal. When a renewal
  shows that the switch's clock is more than 10 seconds off the manager's,
  the condition message says by how much at least; synchronize the switch's
  clock (NTP). This record is kept in the manager's memory only: a manager
  that restarts, or a replica that becomes leader, starts with
  `LeaseObserving` and never reports a switch connected or lapsed before it
  has seen a renewal or waited a whole lease duration. The record of a
  Switch is dropped when the Switch is deleted or its Lease does not exist.

  A failed read of the Lease (a timeout, kube-apiserver unavailable, a
  `forbidden`) is no evidence either way and does not drop the record. The
  condition keeps what the manager saw before, judged by its own clock, and
  its message adds the error and since when, by the manager's clock, the
  reads fail: a switch that renewed stays `LeaseRenewed` until a whole
  lease duration passed since the last renewal the manager saw. If the
  reads fail past that point, the switch is no longer reported connected:
  `LeaseReadFailed` if the reads began to fail before the lease would have
  lapsed (the manager could not look), `LeaseExpired` if a successful read
  already showed the lapse. A failed read is retried after about 2 seconds
  (shortened by up to a quarter at random, so that the reads of many
  switches do not stay in step), doubling up to 30 seconds while reads keep
  failing. A read that kube-apiserver throttled (`429` with `Retry-After`,
  for example from API Priority and Fairness) is not retried before the
  server asked, at most 5 minutes later. The wait delays the next read,
  not the next judgement: the Switch is still reconciled when the last
  renewal the manager saw lapses, and judged from that record without a
  read, so a long `Retry-After` does not keep a lapsed switch reported
  connected. The condition message does not
  carry the time of each read, and the manager writes the Switch status only
  when it changed, so failing reads do not cost a status write each.

The manager reads Leases in `sonic-switches` with the Role
`sonic-operator-switchconfig-compiler` from `config/switchconfig`
(`get` only), so apply `config/switchconfig`. Without it every switch reports `LeaseUnreadable` with a `forbidden`
message.

The network and host objects (`SwitchVRF`, `SwitchVLAN` and so on) are compiled into its SwitchConfig, and the switchlet
applies the sections listed in [What it applies](#what-it-applies). What the objects report is described in [Status of the
network and host objects](#status-of-the-network-and-host-objects).

### Device facts

The switchlet reports the MAC address, SKU, firmware, ports and neighbors of
its switch in the status of its own `SwitchConfig`, the only object besides its `SwitchCommand` and its Lease
that it may write:

- `status.device`: `macAddress`, `sku` and `firmwareVersion`;
- `status.interfaces[]`, one entry per port: `name` (the native name, such as
  `Ethernet0`), `adminState`, `operationalState`, `aliasName`, `macAddress`,
  `neighbor` (from LLDP) and `physicalPort` (false for all but the first
  interface of a broken-out port).

```sh
kubectl get switchconfig -n sonic-switches leaf-01-g1 -o jsonpath='{.status.device}'
kubectl get switchinterfaces -o wide
```

**When.** The switchlet reads them when its SwitchConfig appears and then
every minute, and writes them only when they changed. A changed fact is
therefore in the SwitchConfig about a minute later, and a port or neighbor that flaps
costs one write a minute; what happened between two reads is not reported.
Nothing is read while the switchlet applies a generation or a transaction is
in flight, so a changed fact arrives after it. A read that is running then is
dropped, a status write that was already sent is completed; a generation never
waits for either. If a read fails,
the last report stays, the switchlet logs why, and the switchlet retries after 5
seconds, doubling up to a minute.

**New switches.** The report does not need an applied generation. The compiler
writes a first, empty SwitchConfig for every Switch, the switchlet reports
into it once it enrolled, and the manager creates one `SwitchInterface` per
reported port, named `<switch>-eth<n>-<m>`, with
`spec.adminState` set to the state found. A Switch that is created with
`spec.paused: true` gets no SwitchConfig, and so no report, until the pause
is lifted.

**Limits.** A report holds at most 1024 ports, and at most 256 KiB for them;
beyond that the neighbors, then the aliases of the last ports are left out,
which the switchlet logs. Texts are cut (128 bytes for a neighbor's name) and
stripped of characters that cannot be printed.

**What the manager does with it.** The report is input from the switch. The
manager checks every name and value again, reads it only for the Switch that
controls the SwitchConfig, and creates or updates only `SwitchInterface`
objects of that Switch:

- It never deletes a `SwitchInterface`, also when a report no longer lists the
  port. Delete the object of a port that is gone yourself.
- An object that you declared under the same name for the same port stays
  yours: only its status is filled.
- An object of that name for another switch or port is left alone and named in
  `DeviceReported`.
- Once a switch has 2048 `SwitchInterface` objects, no more are created from
  its report.

The `DeviceReported` condition of the Switch says whether its facts are
current:

| Status | Reason | Meaning |
|--------|--------|---------|
| `True` | `Reported` | The facts are those the switchlet reports. |
| `False` | `ReportNotTakenOver` | A part of the report was not taken over, or objects are still being created. The message names what and why. The rest is current. |
| `Unknown` | `SwitchletNotConnected` | The switchlet is not connected. MAC address, SKU, firmware and ports are its last report. |
| `Unknown` | `SwitchletObserving` | The manager has just started and has not seen the switchlet renew its Lease yet. |
| `Unknown` | `NotReported` | The switchlet has not reported yet, or runs an earlier release that does not report. |
| `Unknown` | `NoSwitchConfig` | The Switch has no SwitchConfig: see its `Compiled` condition. |

A `SwitchInterface` has the same in its `Observed` condition, and its
`status.state` follows it: `Ready` while its values are current, `Failed`
once the switchlet is not connected, `Pending` before the first report. When
the switchlet stops, `operationalState`, `neighbor` and the other values keep
the last report; read them together with `state` or `Observed`. A port that
the report does not list has `Observed` `False` with reason `PortNotReported`
and the states `Unknown`, not `Down`. Reason `IdentityConflict` means that
`spec.handle` and `spec.nativeName` name different ports.

Update the CRDs and the manager before the switchlets. A cluster with the CRDs of
an earlier release drops the facts; the switchlet then tries again every ten
minutes.

### Status of the network and host objects

The manager reads nothing from a switch, so it cannot observe a single object
there. `Ready`, `Synced` and the other conditions of a
`SwitchVRF`, `SwitchVLAN`, `SwitchSystem` and so on follow from what the
switchlet reports for the `SwitchConfig` generation that includes the object.
The SwitchConfig compiler writes them together with `Compiled` and `Applied`.
The manager needs
`--enable-switchconfig-compiler`: without it there is no SwitchConfig, and
nothing updates these conditions.

`Ready=True` means: the switchlet applied a generation that includes the
object as it is declared now, read its configuration back, confirmed the
generation, saved it, and is connected. It does not mean that a BGP session is
established or that traffic flows. As usual, a condition counts only when its
`observedGeneration` is the object's `metadata.generation`; health checks that
read `Ready` and `observedGeneration` work.

| `Ready` | Reason | Meaning |
|---------|--------|---------|
| `True` | `Applied` | See above. |
| `Unknown` | `Pending` | The switchlet has not finished the generation yet. |
| `False` | `RolledBack` | The switch rolled the generation back. The switchlet's message names the entry that failed: the object of that entry says that it failed, the others name that object. If it names none (a deadline passed, for example), every object has the whole message. |
| `False` | a reason of the SwitchConfig, such as `SecretMissing`, `InvalidSpec`, `NotSupportedBySwitchlet`, `ForeignJournalRecords` or `SwitchPaused` | The switchlet does not apply the generation. |
| `False` | the reason of `Compiled`, such as `InvalidConfiguration`, `ConflictingClaim` or `NotRepresentable` | The object is not in the SwitchConfig. |
| `False` | `BFDNotSupportedBySwitchlet` | Only for a `SwitchBGPPeer` with `bfd`. The peer is in the SwitchConfig without it, because the switchlet is too old. See [BFD](/usage/bgp-relay#bfd). |
| `False` | `SwitchPaused`, `RolloutPending`, `SwitchConfigTooLarge`, `SecretReadFailed` and other reasons of a held SwitchConfig | The object as it is declared now is held back. Objects that the hold does not touch keep the status of the generation the switch has. |
| `Unknown` | `ObserveNotReported` | The object has `managementPolicy: Observe`. The switchlet leaves its configuration alone and does not report it, so the object is neither written nor observed. This is not an error. |
| `Unknown` | `SwitchletNotConnected` | The switchlet is not connected. The message has the last known state. |
| `Unknown` | `SwitchletObserving` | The manager has just started and has not seen the switchlet renew its Lease yet. An object that was ready before stays ready meanwhile. |

The other conditions and fields:

- `Synced`, `ConfigurationReady`, `PersistenceReady` and, on host objects,
  `RecoveryReady` are the same as `Ready`: the switchlet reports a generation
  only as a whole.
- `RuntimeReady` is never `True`. While `Ready` is `True`, it is `Unknown` with
  reason `RuntimeNotReported`: the switchlet checks the runtime of VRFs, L3
  interfaces, port channels, VLANs and host settings while it applies a
  generation, but does not report it per object. `runtimeVerified` stays false.
- `exists`, `configurationVerified` and `persistenceVerified` follow `Ready`.
- A `SwitchVLAN` lists in `status.members` the members that the switchlet read
  back for the applied generation, and has no `exists` when it reported none.
- A `SwitchInterface` has these conditions in `status.portConfiguration`.
  `AdminPersistenceReady` is outside it and never `True`: it is `Unknown` while the
  admin state is managed, and `False` with the reason in its message otherwise. See
  [Port admin state](network-resources.md#port-admin-state).

The FRR mode and port breakouts are set when the switch is installed, see
[Base configuration](provisioning.md#base-configuration). The switchlet does not
change the FRR mode, and changes a breakout only if its write ceiling permits it
(see [Port breakouts](#port-breakouts)).

## Flags

```sh
switchlet --switchlet --switchconfig-transactions \
  --transaction-journal-dir=... --network-journal-dir=... \
  --write-ceiling=base,network \
  --switchlet-serial-number=ABC1234567
```

| Flag | Default | Meaning |
|------|---------|---------|
| `--switchlet` | `false` | Required, `true`. A switchlet without it does not start: it has no other mode. It opens no port. |
| `--switchlet-bootstrap-file` | `/etc/sonic-operator/enrollment/bootstrap.json` | Bootstrap written by the ZTP script. Must be mode `0600`. |
| `--switchlet-credentials-dir` | `/var/lib/sonic-operator/switchlet` | Directory (mode `0700`, created by the operator) for the switch's private key and certificate. |
| `--switchlet-serial-number` | | Serial number the join token is bound to. |
| `--switchlet-mac-address` | | MAC address the join token is bound to. If empty, it is read from `--switchlet-mac-address-file`. |
| `--switchlet-mac-address-file` | `/sys/class/net/eth0/address` | File holding the MAC address. |
| `--switchlet-renew-certificate` | `true` | Rotate the certificate through the CSR API. |
| `--switchlet-commands` | `false` | Run the pending request of the switch's `SwitchCommand` and write the result to its status. The ZTP script sets it when the manager runs with its own `--switchlet-commands`. See [Operator commands and kubectl sonic](switchcommand.md). |
| `--switchlet-command-output-bytes` | `65536` | Output kept of one command, at most 262144 bytes. |
| `--switchlet-command-record-dir` | `/host/sonic-operator-switchlet-commands` | Directory (mode `0700`, owned by the switchlet's user, created with its missing parents) for the switch's record of the `Reboot` requests it started. It must be on host storage that survives a reboot, a replacement of the switchlet and a change of the SONiC image: `/host`, not `/var/lib`, which is in the overlay of one image (earlier releases defaulted to `/var/lib/sonic-operator/switchlet-commands`; nothing is migrated). Mount it from the host at the same path when the switchlet runs in a container. No component of its path may be a symbolic link, and no parent may be writable by its group or everyone (unless sticky, like `/tmp`). Without a usable record no `Reboot` runs; a new record refuses every `Reboot` issued before it was created plus 1h2m, and every `Reboot` issued before the switchlet started plus 7 minutes is refused. The switchlet logs the path at startup, warns when there is no record and the directory does not exist (a container without the host directory mounted) or the default of earlier releases holds one, and warns loudly when it creates a new record. Two switchlets must not share the directory: a change of the record holds an `flock` on it, and a switchlet that cannot take it tries a new `Reboot` again later, or, after 30 seconds, refuses a `Reboot` it already marked `Running`; a switchlet that handles a `Reboot` holds an `flock` on `executed-requests.json.claim` until its result is written, and another switchlet that shares the directory leaves that `Reboot` alone meanwhile. See [Operator commands and kubectl sonic](switchcommand.md#the-switchs-record-of-executed-reboots). |

The write ceiling and the per-kind gates limit what the switchlet writes; see
[switchlet flags](switchlet-reference.md).

### What it does

1. **Enrollment.** If the credential directory holds no valid certificate
   for the bootstrap's identity, the switchlet generates an ECDSA P-256 key
   in `client.pem` (mode `0600`). It sends a request for that key with the
   join token to `POST /enroll` and polls for the certificate every 5
   seconds. The key never leaves the switch. The request is stored in
   `enrollment.csr` and every attempt sends the same bytes, also after the
   switchlet restarts: the provisioning server accepts a redeemed token again
   only with the identical request and reports any other as
   `EnrollmentConflict`. A failed attempt is retried after 10 seconds, or
   after a minute once the provisioning server refused the token. The
   provisioning server rate-limits `/ztp` and the enrollment endpoints per
   source address (`--enrollment-rate-per-source`, default 1 request per
   second with a burst of 10); the switchlet's request and polling stay
   well inside that. If the server answers `429 Too Many Requests`, the
   switchlet waits at least as long as its `Retry-After` header asks (at
   most 15 minutes) before it sends the request or polls again. Switches
   behind one source NAT share the limit; raise it for them.
2. **Watch.** An informer watches
   `switchconfigs.sonic.k8c.io` in `sonic-switches` with the field selector
   `metadata.name=<name>`, the
   [name of the switch's objects](provisioning.md#names-of-the-switchs-objects)
   that its enrollment bootstrap gave it (`leaf-01-g1`, for example). This is all the per-switch Role allows. A
   deleted SwitchConfig is not an instruction to remove configuration.
3. **Apply.** Each new generation is translated into requests and is applied through the
   transaction engine: snapshot, journal, arm, apply, verify, confirm, persist, report.
   Before it applies a generation, the switchlet reads the SwitchConfig
   again over a new connection. If kube-apiserver cannot be reached, the
   generation is not started.
4. **Confirm.** The engine confirms a generation by writing
   `status.attemptedGeneration` over a new TLS connection. The write must
   succeed before the deadline. Every status write first reads the
   SwitchConfig, compares its UID with the object the generation belongs
   to, and sends the `resourceVersion` it read with the patch, so
   kube-apiserver refuses it with a Conflict if the object changed in
   between. kube-apiserver ignores `metadata.uid` in a merge patch of a
   CRD's status, so the UID alone would not be a precondition. A
   SwitchConfig that was deleted, or deleted and created again under the
   same name, is never written with the old object's status, and a
   generation of the old object is not confirmed. If the applied
   configuration broke the switch's path to kube-apiserver or its
   credentials, the write fails, and the engine (or the watchdog, if the
   switchlet dies) rolls the generation back and latches it. An outage of
   kube-apiserver also makes the write fail, but does not latch the
   generation; see
   [API outage during confirmation](#api-outage-during-confirmation).
5. **Report.** The switchlet patches `status` only when it differs, with
   the same UID and `resourceVersion` check. It sets
   `appliedGeneration`, `failedGeneration`, the `Configured`, `Running` and
   `Persisted` conditions, `supportedSchemaVersions` and `driver` (name,
   version, capabilities). It reports the [device facts](#device-facts)
   separately, at most once a minute.
6. **Heartbeat.** The switchlet renews the Lease `sonic-switches/<name>`
   every 10 seconds (GET, then update; 40-second duration). It records the
   certificate expiry in the annotation
   `sonic.k8c.io/client-certificate-not-after`.
7. **Offline.** If kube-apiserver cannot be reached, the switch keeps the
   last applied generation and retries with backoff (2 seconds to 5
   minutes). It never reverts a confirmed configuration because the API is
   unreachable.
   While its Switch is [paused](/usage/switch-pause), the switchlet starts no
   generation either, and reports one it holds with reason `SwitchPaused`.
8. **Rotation.** At two thirds of the certificate's lifetime (from its
   notBefore and notAfter), the switchlet renews the certificate with a new
   key through the CSR API, authenticated with its current certificate:
   - It reads the `CertificateSigningRequest`
     `sonic-switch-renewal-<switch>` (the bootstrap carries the name as
     `renewalCertificateSigningRequest`). Together with the switch's Role
     and RoleBinding, the approver writes a ClusterRole and
     ClusterRoleBinding `sonic-switch-renewal:<switch>:<tag>:<generation>`
     that let the switch's identity get, watch and delete this one
     request. The switch
     group may create requests (`config/switch-access/switch_role.yaml`).
   - If there is none, it creates it: signer
     `kubernetes.io/kube-apiserver-client`, usages `digital signature` and
     `client auth`, subject `CN=<identity>, O=sonic-operator:switches`, and
     the lifetime of the current certificate, between 10 minutes and 30
     days. For a certificate shorter than 8 hours 5 minutes, the 5 minutes
     by which Kubernetes' signer moves `notBefore` back (without moving
     `notAfter`) are taken off, so that renewals do not make it longer.
   - A request under the name that is not this identity's pending request
     for the renewal key (left by an earlier identity, for another key, or
     denied or failed) is deleted, with its UID as precondition, and the
     renewal is requested again. The approver denies and deletes a renewal
     it refuses (the identity is no longer enrolled at that generation, its
     RoleBinding is gone, or the request does not ask for exactly its own
     identity); the switchlet then logs that its request disappeared and
     requests it again a minute later.
   - The approver approves a renewal of the requester's own identity while
     the Switch is enrolled at that generation and its RoleBinding binds
     the identity. Once the signer issued the certificate, the switchlet
     installs it with the new key, deletes the request so that the name is
     free for the next renewal, and reconnects, so that the watch, the
     Lease and every later request use the new certificate.
   - If the switch may not read its request (`ErrRenewalUnreadable`: its
     access was revoked, or the approver predates the per-switch
     ClusterRole), it creates nothing, keeps its current certificate and
     tries again hourly.

   After expiry it re-enrolls with its existing key; see
   [Re-enrollment after expiry](#re-enrollment-after-expiry).
9. **Clock skew.** The signer backdates a certificate's notBefore a
   little. If the switch's clock is further behind, a certificate just
   issued is not valid yet by the switch's clock. The switchlet keeps it,
   does not enroll again and logs `the switch's clock is behind the
   certificate signer's` with both times until the clock reaches notBefore.
   kube-apiserver checks the client certificate by its own clock; the
   switch still checks kube-apiserver's certificate by the skewed clock.
   Synchronize the switch's clock (NTP).

### What it applies

Schema version 1, these sections only:

- `system` (without `hostname`)
- `management`
- `ports`, with their `qos` and `buffers`
- `portChannels`, with their `vlans`
- `vlans`, with their `l2vni` and `dhcpRelay`
- `vrfs`
- `l3Interfaces`
- `staticRoutes`
- `bgp`
- `bgpPeers` (without `passwordSecretKey`, see [BGP passwords](#bgp-passwords))
- `vxlan`
- `evpnPeers`
- `aclTables` with `stage: Ingress`
- `qos`
- `buffers`
- `mlag`, once it is released (see [MLAG](#mlag))
- `breakouts`, with the group `breakout` in the write ceiling (see [Port
  breakouts](#port-breakouts))

A generation with any other section, with `system.hostname`, or an ACL table with another stage
(`aclTables[<name>].stage Egress`) is refused as a whole with
reason `NotSupportedBySwitchlet`, and nothing of it is applied. The message
names each refused part. Records carry owner IDs derived from the kind and
key (`switchlet-<hash>`).

#### Port breakouts

`breakouts` sets the breakout mode of parent ports. The switchlet applies it
only if its [write ceiling](switchlet-reference.md#local-write-ceiling) has the
group `breakout`; the default does not. It then reports the capability
`breakout` in `status.driver.capabilities`, and the operator copies
`spec.baseConfiguration.breakouts` of the `Switch` into the `SwitchConfig`:

```yaml
spec:
  baseConfiguration:
    breakouts:
      - port: Ethernet0
        mode: 4x25G[10G]
```

For a switch without the capability the list stays a setting of the [first
boot](provisioning.md#port-breakouts). A `SwitchConfig` with `breakouts` for a switchlet without
the group is not applied at all, with reason `NotSupportedBySwitchlet`.

**Compare the list with the switch before you add `breakout` to the write
ceiling.** Until then a change of the list has no effect after the
installation, so the list can be out of date. As soon as the switchlet has the
group, the list applies:

- if one port differs from its entry and nothing uses it, it is broken out, which
  interrupts its traffic;
- if two or more ports differ, every generation is held back, also changes that
  have nothing to do with breakouts, until the list is corrected.

Compare the entries with `show interfaces breakout current-mode` on the switch, and
correct the list first.

**Breakouts have been tested on one hardware switch, on a port without a cable.**
Splitting it into four 25G ports and changing it back, a rollback by the restarted
switchlet and by the watchdog alone, and a reboot worked, and the other ports stayed up.
A change took about 23 seconds. Not tested on hardware: the link and traffic of the new
ports, a port that was in use shortly before, which can take longer, and ports with buffer
or QoS settings. Try it on an unused port of a switch with console access first. A
breakout interrupts the traffic of the parent port and all its child ports.

A generation can break out one parent port, and must change nothing else. Take
these steps, one generation at a time:

1. Remove everything that uses the port and its child ports: IP addresses, VLAN
   and port channel memberships, ACL bindings, QoS and buffer settings, and
   managed fields of its `SwitchInterface`.
2. Change the breakout.
3. Configure the new ports.
4. Delete the `SwitchInterface` objects of ports that are gone. The operator never
   deletes them; they stay with the state `Failed`.

New ports are admin down (`childAdminState: Down`) until a `SwitchInterface`
sets them up. The port that keeps its
name (`Ethernet0`) also keeps its admin state, MTU and description. An entry of a port
that has its mode already is only checked, and a port that is taken out of the
list keeps its layout.

The switchlet refuses the breakout, changes nothing and tries again later if:

- the generation also adds, changes or drops something else;
- a row of CONFIG_DB refers to a port that the breakout deletes or creates and is not one
  of the default rows that SONiC writes for every port. The message names the
  rows, also those that the operator does not manage. A `BUFFER_PG` row with a
  `pg_lossless_…` profile counts as a default only if `buffermgrd` writes it: its
  group is in the port's `pfc_enable`, its profile is the one of the port's speed
  and cable length, the cable length is not `0m`, and the buffer model is not
  dynamic. Remove any other one first. If only the field `pfc_enable` was deleted
  from the port's `PORT_QOS_MAP` row, `buffermgrd` keeps the old value in memory
  and writes the row again, so the breakout can fail repeatedly until swss is
  restarted, which interrupts all traffic;
- the ports differ between CONFIG_DB and `config_db.json`: a reboot would not
  bring the present ports back. Save or undo the change;
- the platform files do not offer the mode, or the present ports are not
  exactly those of a mode;
- SONiC does not run the present ports, or still uses one of them, for example
  as a router interface;
- SONiC has not finished its start, which can take about two minutes after a reboot:
  `APPL_DB` has no `PORT_TABLE:PortInitDone`,
  `portmgrd` has not set the ports up yet, or, if all are down, not their MTU. If
  `mtu` was removed from a port in CONFIG_DB, set it again: `portmgrd` keeps the
  previous one. If somebody set a port down with `ip link`, run
  `config interface startup <port>`: `portmgrd` does not correct it by itself.

**Until the reason is gone, the whole generation waits**, with reason
`NotApplied`, and so does every later one with the same breakout. Take the
breakout back if something else is urgent. The `Switch` stays `Ready` meanwhile, because
it runs its last configuration: `kubectl get switches` then shows different values under
CONFIG and APPLIED.

The switchlet shuts the old ports down, waits up to 20 seconds until SONiC has
done that, deletes them, waits until SONiC has removed them, adds the new ones and checks that SONiC runs them. Only then is
the generation confirmed and saved. The transaction has 150 seconds. If something fails
or the deadline passes, the switchlet or the rollback watchdog puts
the previous ports back. If SONiC does not shut the ports down, nothing is
deleted, and they are only set up again. A breakout whose deadline passed, for example
because only the watchdog was left to put the ports back, is not tried again until the
`SwitchConfig` changes. If the switchlet restarts before the deadline, it puts the ports
back and tries the breakout again, until it was interrupted twice. The watchdog must know the group `breakout`: a switch
installed with an earlier release needs a new watchdog ([upgrade](../site-artifacts.md#watchdog-upgrade) or
another run of its ZTP script), and gets the new ceiling only from another
run of its ZTP script or a reinstallation. Until then the switchlet refuses the breakout.

A rollback that cannot go on, because SONiC does not remove a port or somebody
changed the ports meanwhile, says so in the condition `Configured` of the
`SwitchConfig` ("previous rollback still incomplete"), in the log of the
switchlet and in that of the watchdog. The message names the rows and the
manual step. The rollback is retried, also with every delivery, and nothing else is
written until it is done. While the message says so, a reboot also brings the
previous ports back: they are still in `config_db.json`. But a reboot drops
**every** unsaved change of CONFIG_DB on the switch, not only that of these
ports. Compare CONFIG_DB with `config_db.json` first, and do not run
`config save`, which would save the unfinished breakout.

#### Ports

A port with `adminState`, `speed`, `mtu` or `fec` becomes one request:

- `speed`, `mtu` and `fec` are **adopted, not changed**. They must equal what
  the switch is configured with. Another value rolls the generation back.
- `adminState` is **set** on the switch. A SwitchConfig holds it only for a
  `SwitchInterface` with `managementPolicy: Manage` and the annotation
  `sonic.k8c.io/manage-admin-state: "true"`.
  Shutting down the port that carries the switch's path to kube-apiserver
  makes the generation unconfirmable, so it is rolled back.

A port that is listed only for its `vlans` is not owned. A port that a later
generation no longer lists keeps its configuration; only the record goes.

#### System and management

The settings of `system` (NTP, SNMP, syslog, DNS and the time zone) become one request, `management` another. The
switchlet applies them as described in
[How it is applied](/usage/host-resources#how-it-is-applied):
a 120-second deadline for the generation, and a rollback of the tables, the
native files, the addresses, the routes and the MAC address. The switchlet needs
`host` in `--write-ceiling` and `--host-journal-dir`, and for the published
image `--host-unit-dir`. Without them the generation is not applied.

Also:

- **The management address can move.** The switchlet confirms by writing its status to kube-apiserver
  over a new connection, so any change after which the switch still reaches
  kube-apiserver is kept, and any other is rolled back. An address change that
  is kept can still make the switch unreachable for you.
- **A changed Secret value is a new generation.** After an SNMP community or
  passphrase changes under the same key, the switchlet applies it like any
  other change; see [Changed Secret values](#changed-secret-values).
- **Settings that are not the operator's are not replaced.** The first generation
  that sets NTP, SNMP, syslog, DNS, the time zone or the management interface is rolled back with
  `ForeignConflict` if it would change or remove what is on the switch. See [Taking
  over existing settings](/usage/host-resources#taking-over-existing-settings).
- **A deleted object leaves its settings and gives up the claim.** Once a generation
  without `system` or `management` is confirmed, these settings are no longer the
  operator's. A new object is then refused with `ForeignConflict` if it would change them.
  See [Deleting an object and creating it
  again](/usage/host-resources#deleting-an-object-and-creating-it-again).
- **Settings of another owner are not taken over.** The switch's host record
  (`--host-journal-dir`) keeps who set `system` or `management`. A record of the same
  switch name is continued. With a record
  of another switch name or of a manager that wrote the settings itself, the
  generation is rolled back (`claimed by another object`). Reprovision the switch.

`system.frrMode` is **checked, not changed**. Before the generation is
applied, the switchlet compares it with `docker_routing_config_mode` and
`frr_mgmt_framework_config` of `DEVICE_METADATA|localhost` in CONFIG_DB.
If the switch is configured for another mode, or the two fields contradict
each other, nothing is applied and `Configured` is `False` with reason
`RoutingModeMismatch`. The switchlet looks again every 5 minutes. Provision
the switch with the mode the SwitchConfig names. The refusal holds back the
whole generation, also changes that have nothing to do with routing; what the
switch runs stays as it is.

The compiler takes the mode from `spec.baseConfiguration.frrMode` of the Switch
(see [Base configuration](provisioning.md#base-configuration)), if its
SwitchConfig contains BGP. A switch
   without BGP runs in either mode.

Otherwise `frrMode` is empty and the mode is not checked: BGP on a switch in
another mode then fails while it is applied, and the generation is rolled back.

SNMP credentials are sent only to the switchlet's own transaction engine. They
are never in the status, in a log, or in the output of `kubectl sonic diff`.

#### ACLs, QoS and buffers

Each part becomes a request of the switchlet, which checks it, verifies it and can
roll it back:

| SwitchConfig | Request |
|---|---|
| `aclTables[]` | `ACLPolicy`, and `ACLBinding` when `interfaces` is not empty |
| `qos.maps[]`, `qos.schedulers[]` | `QoSMap`, `Scheduler` |
| `ports[].qos` | `QoSBinding` |
| `buffers.pools[]`, `buffers.profiles[]` | `BufferPool`, `BufferProfile` |
| `ports[].buffers.priorityGroups[]`, `ports[].buffers.queues[]` | `BufferPG`, `BufferQueue` |

- The switchlet needs `traffic-policy` in `--write-ceiling`, for example
  `base,network,traffic-policy`. Without it the generation is not applied.
- The limits of the kinds apply here too: see
  [ACL and QoS traffic policy](/usage/traffic-policy) and
  [Buffers](/usage/buffers). In particular, the rules of a bound ACL cannot
  change, and the switchlet refuses QoS bindings and buffer writes when the
  switch's SONiC build does not provide the evidence it needs. A refused
  request rolls the whole generation back.
- The switchlet writes ingress ACLs only, so an egress table is refused before
  anything is applied.
- A routed port, or a member of a port channel, cannot have ACL, QoS or buffer
  rows of its own. Rows of other ports do not matter. See
  [Coexistence with other configuration](/usage/lag-l3-mappings#coexistence-with-other-configuration).

#### MLAG

A switchlet cannot see its peer, so MLAG is applied in steps. The manager
compares both sides, both switchlets check their own switch, and the manager
then releases one switch after the other. You only create the two
`SwitchMLAG` objects; see
[How MLAG is applied](redundancy.md#how-mlag-is-applied) for
what the manager requires and reports.

What the switchlet does depends on `spec.mlag.mode`:

- **`CheckOnly`, or no mode.** Nothing is written, deleted or claimed. MLAG
  configuration that the switch already has stays as it is. With a `checkID`,
  the switchlet runs its checks and reports in `status.mlag`. The rest
  of the generation is applied whatever the check says.
- **`Apply`.** The section becomes one request. The switchlet repeats its checks before it writes. If they fail, the whole
  generation is rolled back.

An unknown mode is refused with `NotSupportedBySwitchlet`.

`status.mlag` holds `checkID`, `eligible`, `reason`, `message` and
`checkedAt` (the switch's clock). The reasons:

| Reason | Meaning |
|---|---|
| `Eligible` | The switch can take the section |
| `OutsideWriteCeiling` | `--write-ceiling` lacks `network` or `redundancy` |
| `ConsumerNotReady` | No trusted, running `iccpd` and `mclagsyncd`, no [build manifest](mlag.md#trusted-build-manifest), or no container access |
| `DependencyMissing` | A port channel, its members or the local address is missing, or the switch has another MLAG domain |
| `PeerUnreachable` | The peer address is not reachable from the local address over a data port |
| `ConfigurationConflict` | The section would change or remove MLAG configuration the switch has. The switchlet only adds to it |
| `CheckFailed` | The check could not run, for example because the switch was busy |

While `CheckOnly` is set, the check runs every 30 seconds. The report is
written when its content changes, and an eligible one also every 2 minutes, so
that the manager sees that it is recent. Both end with the release: the report
then stays as it was.

The switch never deletes MLAG configuration. When the `SwitchMLAG` is deleted,
the section goes, the switch keeps its rows and reports them with
`DeleteBlocked`.

#### VLANs

Each entry of `spec.vlans` becomes one VLAN request, with the members that
`ports[].vlans` and `portChannels[].vlans` give it: `untagged` for the
access VLAN, `tagged` for each VLAN ID in a tagged range. Its owner is `switchlet-<hash>` of `VLAN|<id>/<SwitchVLAN UID>`. All VLAN requests go through the transaction engine with
the rest of the generation: verified, confirmed by the status write, and
rolled back otherwise. Observed `VLAN` keys in
`spec.ownership.observed` are not sent, because delivered kinds own fields
of VLAN keys.

A VLAN that `spec.vlans` lists and `spec.ownership.observed` names gets no VLAN
request: it is listed only for its `l2vni` or `dhcpRelay`. The compiler marks
it so when the VLAN has an `Observe` `SwitchVLAN` or none that it manages. The
VLAN must then exist on the switch.

VLAN requests come before the VLAN interfaces, so that one generation can create both.

A member that names a VLAN ID not in `spec.vlans`, a port that lists a VLAN
twice (also untagged and tagged), or an invalid range is refused with reason
`InvalidSpec`.

Who owns what:

- **The owner of a VLAN is its `SwitchVLAN`.** The SwitchConfig carries the
  policies and the UID of the `SwitchVLAN` (`spec.vlans[].reconcilePolicy`,
  `deletionPolicy`, `ownerID`). With [`Owned`](/usage/vlans#removing-members-owned) and `Delete`, only members and
  VLANs that this switch added for that `SwitchVLAN` are removed. A missing
  policy means `Additive` and `Orphan`. `Delete` also needs the switchlet flag
  `--switchconfig-ownership-file`. A switchlet that cannot do what a
  `SwitchVLAN` asks for is reported in its
  [`Downgraded` condition](/usage/vlans#the-downgraded-condition).
- **Another `SwitchVLAN` with the same VLAN ID** never inherits members. When
  one generation replaces the first with the second, the first one's
  `deletionPolicy` decides. With `Delete`, its members that the second does
  not list are removed, the others pass to the second without leaving the
  switch. With `Orphan`, all of them stay and are foreign from then on.
- **A `SwitchVLAN` that exists but is not applied keeps its VLAN.** One in
  `Observe`, or one that the compiler leaves out (for example because it
  conflicts with another object, or lists a port channel that has no
  `SwitchPortChannel`), is in `spec.vlans` with its `ownerID` and in
  `spec.ownership.observed`. The switchlet writes nothing for it and keeps
  what it recorded. Only a `SwitchVLAN` that is deleted ends that.
- **The switchlet reports the members.** After a generation is confirmed, the
  switchlet reads the members of the VLANs it manages from the switch and
  writes them to `status.vlans`, with the generation they were read for. A
  member that CONFIG_DB no longer has, but SONiC still does (APPL_DB), is
  listed. The intent layer gives up a port of a Subnet only when
  `status.vlans.generation`, `status.appliedGeneration` and
  `metadata.generation` are equal and the port is not listed for the VLAN of
  that `SwitchVLAN`. The report is bounded to 512 KiB; beyond that the VLANs
  with the most members are left out, and their ports stay held.

Two everyday changes:

- **Moving a port's untagged VLAN.** Drop the port from one `Owned`
  `SwitchVLAN` and add it to the other. If one generation has both changes,
  the switch removes the port first, waits until SONiC took it out, and then
  adds it. A rollback goes the other way round. The port must have been added
  by the switchlet: one that was in the first VLAN before stays there, and the
  generation is rolled back and latched. Take it out on the switch
  (`config vlan member del <VLAN> <port>`), then make a change that the
  compiler turns into a new generation.
- **Deleting a port channel that is a VLAN member.** Remove the port channel
  from its `Owned` `SwitchVLAN`s and delete the `SwitchPortChannel`; one
  generation can carry both. The switch takes it out of the VLANs first and
  then deletes it. While a `SwitchVLAN` still lists it, or with an `Additive`
  one, it stays a member. Its deletion is then blocked, and `Configured`
  reports `DeleteBlocked`. Update the `SwitchVLAN`: the next generation
  deletes the port channel.

If SONiC does not take a member out within 15 seconds, the generation is
rolled back. For a port channel it is tried again.

**Upgrading a switchlet that applied every VLAN as Additive.** Its records do
not say which `SwitchVLAN` a member belongs to. Nothing on the switch changes
at the upgrade and nothing needs manual work:

- Once the applied SwitchConfig carries `ownerID`s and no change is in
  flight, the new switchlet writes the owners into its records. The members
  that the earlier version added can be removed from then on.
- If the first generation with `ownerID`s also changes a VLAN, the new owner
  takes over the members it lists. A member that this very generation drops
  stays on the switch, because nothing says who added it. To avoid that,
  upgrade the manager first, or change nothing until `status.vlans` appears.
- A member that was dropped while every VLAN was Additive is no longer
  recorded. Remove it on the switch by hand.
- With an older manager, the SwitchConfig has no `ownerID`s and no policies:
  every VLAN stays Additive.

Do not downgrade the switchlet once it recorded owners. The older version
does not find its own records: a VLAN of a `SwitchVLAN` with
`deletionPolicy: Delete` may be refused, or removed and created again.

#### VXLAN, EVPN and DHCP relay

`vxlan`, `vlans[].l2vni`, `evpnPeers` and `vlans[].dhcpRelay` come from `SwitchVXLANTunnel`, `SwitchVLANVNI`, `SwitchEVPN`, `SwitchEVPNPeer`
and `SwitchDHCPRelay`. The switchlet needs
`redundancy` in `--write-ceiling` for all but the relay. The checks and the
order of [EVPN/VXLAN](/usage/evpn-vxlan#deployment-order) apply.

**Peers come up last.** A generation can create BGP and EVPN peers with
`adminState: Up`, also the first one of a new or reinstalled switch. A session
must never run without its filters and limits, so the switchlet applies such a
generation in steps, inside one transaction:

1. It writes everything, with the peers that have no session yet shut down.
   These are the peers that CONFIG_DB does not have or has shut down.
2. It checks that the generation is in effect: FRR runs those peers shut down
   with their complete policy and, for EVPN, the L2VNIs are in FRR and in the
   switch hardware. If that does not hold within 15 seconds, no peer is
   enabled.
3. It enables the EVPN address families, then the BGP peers.
4. It verifies the whole generation and confirms it over a new connection to
   kube-apiserver, as always.

A failure at any point rolls everything back, and nothing is saved before the
confirmation. The rollback first shuts down the sessions that the generation
started and waits up to 3 seconds for FRR, then removes the configuration.

A generation is verified without waiting for a session to be established. If
the path to kube-apiserver uses routes of the new peers, the confirmation is
tried until the deadline of the transaction; a session that needs longer than
that means a rollback.

A session that is already enabled is never shut down to get a change through.
The generation is refused and rolled back, and the message names what to do.
Set the BGP peers to `Down` in a generation of their own, and the EVPN peer too
if its policy changes. Then make the change; the same generation can set the
peers to `Up` again. This applies to:

- a change to the policy of an enabled peer (address families, prefixes,
  limits, remote ASN, local address; for BFD see
  [BFD](/usage/bgp-relay#bfd)), or an EVPN peer added to an enabled BGP
  peer;
- a change to `bgp`, such as `prefixes`, while a peer of the instance is
  enabled;
- a first `SwitchEVPN` in state `Up` while any BGP peer is enabled;
- another set of L2VNIs once EVPN is advertised, while any BGP or EVPN peer is
  enabled. Here the generation that changes the L2VNIs may also be the one that
  sets the peers to `Down`: the switchlet shuts them down first and waits for
  FRR. All peers of the switch must be `Down` in it.

The SwitchConfig does not carry everything the device objects hold. The
switchlet recovers it, or refuses the generation with reason `InvalidSpec` and
the name of the part:

- An EVPN peer takes its remote ASN from the entry of `bgpPeers` with the same
  address in the default VRF. Without that entry, or with another
  `localAddress` there, it is refused.
- A `Leaf` peer lists route targets instead of L2VNIs. Each route target
  belongs to one L2VNI of a switch, so they name the L2VNIs. Route targets of
  no L2VNI, only some of an L2VNI's, or shared by two L2VNIs are refused.
- A relay runs in the VRF of the VLAN interface in `l3Interfaces`, otherwise
  in the default VRF.
- `evpnAdminState: Down` with no L2VNI marked `advertise` sends no EVPN
  request: a tunnel without a `SwitchEVPN` looks the same. To withdraw the
  advertisement, set the `SwitchEVPN` to `Down` and keep its mappings.

**Limits.** The switch has 45 seconds to apply and verify a generation, and it
checks the tunnel, the EVPN advertisement and the EVPN peers one at a time.
The switchlet sends a generation as a whole and therefore refuses, with reason
`NotSupportedBySwitchlet` and before anything is written:

- more than 8 entries of tunnel, EVPN advertisement and EVPN peers together,
  which is 6 EVPN peers on a switch that advertises L2VNIs and 7 on a spine
  that does not;
- more than 64 L2VNIs, which are checked together.

Enabling new peers takes about 12 more commands in SONiC's containers, whatever
the number of peers. That is about 3 seconds in the estimate the limits are
based on, plus the time until FRR and the hardware have the generation. The
estimate leaves little room at the limit: about 40 of the 45 seconds for a first
generation with one L2VNI and 6 BGP and EVPN peers.

The limits come from an estimate and were not measured on switch hardware. DHCP
relays are checked one at a time too, but have no limit. A
generation that still runs out of time is rolled back.

**Not removed.** An EVPN advertisement, an EVPN peer or a relay that a later
generation no longer lists stays on the switch. Set peers
to `Down` before you remove them.

**Changed L2VNIs.** L2VNIs are added to and removed from an applied
advertisement while every peer is `Down`. Only rows that the switchlet wrote are
removed. An L2VNI on the switch that the operator did not create, or one that
was there before the operator managed it and would have to go, refuses the
change; the message names the row. To change the VNI, RD or route targets of a
VLAN, remove its L2VNI in one generation and add the new one in the next. The
last L2VNI goes only with `evpnAdminState: Down`.

A switchlet from before this change reads the journal as before. It refuses
again to change the set that was applied last.

#### Records that no switchlet wrote

A switch whose journals hold records that no switchlet wrote is refused with
reason `ForeignJournalRecords`: the switchlet cannot tell whose configuration
they stand for, so it writes nothing. [Reinstall the
switch](provisioning.md#reinstall-a-switch) through ONIE, which clears the
journals. Do not delete them by hand: the configuration
they record would then belong to nobody.

The switchlet looks at the network journal and at the ownership record, for
the kinds it applies. It does not look at the VLAN authority and breakout
journals, nor report records of kinds it does not apply. It also does not look
when the engine's journal says that the current generation of the same
SwitchConfig object is applied already. A SwitchConfig that was deleted and
created again is always checked.

Referenced Secret keys are read from the switch's own Secret
`sonic-switches/<name>`. A Secret or key that does not exist is reported
as `SecretMissing`. Any other error reading the Secret (kube-apiserver
unavailable, a timeout, `403`) is retried with backoff and does not change
the status.

#### Changed Secret values

The SwitchConfig names the keys of the switch's Secret, not their values. So
that a changed value reaches the switch, the compiler counts the changes in
`spec.secretRevision`:

- The compiler polls the Secrets that the device objects refer to every 30
  seconds and copies the values into `sonic-switches/<name>`. When a
  referenced value differs from the copy, or is missing there, it raises
  `spec.secretRevision` by one. That is a new generation, which the switchlet
  applies with the values its Secret holds then.
- The generation is an ordinary one: it is confirmed over a new connection,
  rolled back and latched like any other, and the staged rollout and
  `spec.paused` hold it back. While it is held, the switch's Secret keeps the
  old value, unless the manager stopped between writing the Secret and the
  SwitchConfig. A value that is changed back before its release is no change.
- The number is a count. It is not derived from a value, and no hash of a
  value is published. The annotation `sonic.k8c.io/secret-revision` on the
  switch's Secret holds the count of the values in it; do not change it.
- If the value changes again while it is held, the count stays the same and
  the newest value is written on release.
- The switchlet does not watch its Secret. Editing `sonic-switches/<name>`
  by hand applies nothing by itself: the compiler puts the referenced value
  back, with a new generation. Deleting that Secret also produces one.
- A value that changed before the manager was upgraded to a version with
  `spec.secretRevision` is not noticed. It is applied with the next
  generation. Apply the CRDs before the manager, or the count is dropped.

#### BGP passwords

`bgpPeers[].passwordSecretKey` is refused as `NotSupportedBySwitchlet`, and
nothing of the generation is applied. The field is reserved: `SwitchBGPPeer`
has no password field, so the compiler never sets it, and the switchlet's BGP
backend cannot write a password.

The reason is SONiC. In 202511 and 202611, `frrcfgd` turns the field
`auth_password` of `BGP_NEIGHBOR` into `neighbor <IP> password <value>
encrypted`, and so does the template that configures FRR when the `bgp`
container starts. FRR does not know `encrypted` and rejects the whole command
([sonic-buildimage#19946](https://github.com/sonic-net/sonic-buildimage/issues/19946);
the fix, [#20249](https://github.com/sonic-net/sonic-buildimage/pull/20249), is
not merged). Do not set `auth_password` by hand either:

- FRR runs the peer without a password. A neighbor that has one gets no
  session; with a neighbor that has none, the session is up but not
  authenticated.
- `frrcfgd` writes the value in clear text to the syslog of the switch, which
  may forward it to a remote server.

A password that is set on the switch by hand is not owned by the operator.

### Lost ownership record

With `--switchconfig-ownership-file`, a switch that lost its ownership
record deletes nothing and reports `Configured` with reason
`OwnershipUnknown` on every pass. The message names the annotation that
confirms the claims of the applied generation, for example
`sonic.k8c.io/confirm-ownership=4`. The switchlet then sends that generation
once more with the confirmation, and the switchlet records its claims.

If that transaction rolls back, the rollback restores the generation, so it
stays reported as applied: `appliedGeneration` is unchanged,
`failedGeneration` is not set and `Running` and `Persisted` stay `True`.
`Configured` keeps reason `OwnershipUnknown` and says that the confirmation
was rolled back. The engine latches the generation number, so the switchlet
does not send it again; confirm the claims of the next generation instead.

### API outage during confirmation

A generation that is not confirmed before its deadline is always rolled
back: while it is active, the switch cannot tell whether the generation or
an outage of kube-apiserver is the cause. Afterwards, with the previous
configuration restored, the switchlet reads its SwitchConfig over a new
connection, for up to 30 seconds:

| kube-apiserver | Result |
| --- | --- |
| Answers, also with a refusal such as `403` | The generation is taken as the cause and latched: reason `RolledBack`, `status.failedGeneration`. It is not attempted again until the SwitchConfig changes. |
| Does not answer, or answers with a `5xx`, `408` or `429` | The attempt is inconclusive. The generation is not latched and is applied again once kube-apiserver answers. |

The 30 seconds give the network time to come back after the rollback, so
that a generation that cut the path does not pass for an outage. In turn, an
outage that ends within them latches the generation. Other writes on the
switch stay frozen until the check has ended.

After an inconclusive attempt:

- The switchlet logs it. While kube-apiserver is unreachable, status cannot be
  written. Once it is reachable, and before the generation is applied again,
  `Configured` turns `False` with reason `Inconclusive` and the attempt's
  number.
- The switchlet retries with its usual backoff (2 seconds to 5 minutes), so
  after a long outage it can take up to 5 minutes until the generation is
  applied.
- At most 3 attempts are made: if the third is not confirmed either, the
  generation is latched. The count is kept in the transaction journal and survives an
  switchlet restart. It is one count with the attempts that a switchlet restart, a
  reboot or a switch that was not ready ended, each of which keeps its own
  limit (2 for restarts and reboots, 5 for not ready), so a mix of them can
  latch earlier. To apply a latched generation again, change the
  SwitchConfig.

A rollback by the watchdog latches as before, and so does a deadline that
passed while the switchlet was not running: neither can check kube-apiserver.

### Kept configuration of dropped objects

With `--switchconfig-ownership-file`, a generation that drops an object
deletes its configuration, except where the switch does not or cannot (see
[Ownership and deletes](switchlet-reference.md#ownership-and-deletes)). The generation is
then applied, with `Running` and `Persisted` `True`, but `Configured` is
`False`, reason `DeleteBlocked`. The message names the claims, their first
CONFIG_DB keys and the reason, for example a removed BGP instance. A staged
rollout counts the switch as unhealthy meanwhile.

The switchlet reads this from the switch's records on every pass, so the
report survives a restart and covers every claim that the generation does not
want: also those of kinds the switch never deletes (MLAG, EVPN, buffers)
and those dropped while the ownership record was lost. Ports are left out: a
port is never deleted, so nothing was blocked. A delete that was
blocked for a reason that passes, such as a reference, is tried again with
the next generation. For the rest, release the claims (see
[Releasing kept configuration](switchcommand.md#releasing-kept-configuration)).

Without the ownership record, the switchlet never deletes and does not report
what it kept; `kubectl sonic diff` still lists it as `Extra`.

### Re-enrollment after expiry

Once the certificate expired, the switchlet cannot reach kube-apiserver and
the Switch reports `CertificateExpired`. The switchlet then retries
enrollment every minute with the join token in its bootstrap. That token
belongs to the window the switch first enrolled in and is refused. To
re-enroll:

1. Set `spec.enrollment.reopenWindow` on the Switch to a new value (for
   example a timestamp). This opens a new window for the same generation and
   identity.
2. Run ZTP on the switch again while the window is open. The generated
   script fetches the new window's join token and rewrites
   `bootstrap.json`.
3. The switchlet reads the bootstrap again on its next attempt and enrolls
   with its existing key and its stored request. With manual approval, an
   operator approves the request as for the first enrollment.

The switchlet does not fetch a join token itself.

### New identity

Bumping `spec.provisioningGeneration` gives the switch a new identity and
revokes the old one, also while the old certificate is still valid: every
request of the switchlet is then refused with `403 Forbidden`. After ZTP
ran again and wrote the new identity's bootstrap, the switchlet re-enrolls
as the new identity with its existing key. It
reads the bootstrap (with the same `0600` checks as at start) every minute
and at once when kube-apiserver refuses a request with `401` or `403`, and
re-enrolls only if the bootstrap names a newer identity of the same
switch. Identities are `switch:<name>:<tag>:<generation>`, the tag taken
from the Switch object's UID:

- a newer generation of the same object re-enrolls;
- the same or an earlier generation is a stale bootstrap (an earlier ZTP
  run, a restored file). It is logged and ignored, also at switchlet start, so
  that it can neither replace a newer identity nor block the start on a
  spent join token;
- another object of the same name (the Switch was deleted and created
  again) cannot be ordered against the certificate's identity. The
  switchlet keeps its certificate while kube-apiserver accepts it and
  re-enrolls once kube-apiserver refuses it (see below);
- a bootstrap for another switch name is logged and needs a switchlet restart.

kube-apiserver refuses the certificate when it answers any request with
`401 Unauthorized`, or when it answers the heartbeat's read of the
switch's own Lease with `401` or `403`. RBAC grants that read to every
enrolled identity (the per-switch Role), and no admission policy sees a
read, so a `403` there means the identity was revoked. A `403` (or `422`)
on any other request is not taken as a refused certificate: the admission
policies in `config/switch-access/switch_policy.yaml` deny a write of a
valid identity this way, and so does RBAC for a Role the approver has not
created yet. Once the Lease read is answered again, the certificate counts
as accepted, also when the Lease update that follows is denied. One
refusal counts for three renew intervals (at least 30 seconds); the
heartbeat renews the evidence every 10 seconds while the refusal lasts.

One re-enrollment attempt while the certificate is still valid is bounded
(2 minutes). If it fails, for example because the join token is spent or
refused, the switchlet keeps its certificate, renews it when it is due, and
tries again after a minute: it never gives up a working certificate before
the new one is installed. An issued certificate is checked before it is
written, so an expired one never replaces a valid `client.pem`.
Re-enrolling itself applies and reverts nothing. The new generation's
`SwitchConfig`, Secret, Lease and `SwitchCommand` have
[another name](provisioning.md#names-of-the-switchs-objects), so the switchlet
waits for a transaction in flight, ends (`the switch enrolled as an identity
whose SwitchConfig, Secret, Lease and SwitchCommand have another name` in the
log), and systemd starts it again with the new name. It then applies the new
`SwitchConfig` once, as a transaction that changes nothing if the configuration is
the same, and renews its Lease and requests renewals as the new identity.
This needs `--switchlet-renew-certificate` (default `true`), like
re-enrollment after expiry.

At switchlet start the switchlet enrolls before it starts when the bootstrap
names a newer provisioning generation than its certificate (or another
Switch object, with `--switchlet-renew-certificate=false`), although the
certificate is still valid: the newer generation revoked it. It does not
start until that enrollment succeeds: it applies no configuration and
does not renew its Lease, and the switch keeps its last applied
configuration. Every failed attempt is logged with its error, and at the
first failure and then every 5 minutes the switchlet logs
`switchlet: not starting: ...` with both identities and what to do. If the
join token in the bootstrap is spent or its window closed, open a new
window for the new identity (`spec.enrollment.reopenWindow`, or
`spec.provisioningGeneration`) and run ZTP on the switch again; the
switchlet reads the rewritten bootstrap on its next attempt (every minute
once the token was refused).

## Known gaps

- **Re-enrollment needs a ZTP run.** After expiry the switchlet uses the
  join token of its bootstrap and does not fetch a new one. An operator has
  to reopen the window and run ZTP on the switch again.
- **The artifact supervisor needs a ZTP run to be upgraded.** So does the
  watchdog, unless [watchdog upgrades](../site-artifacts.md#watchdog-upgrade) are
  turned on.
  Once a switchlet was upgraded from the cluster, its write ceiling changes
  only with a reinstallation of SONiC. The switchlet itself is upgraded through a `SwitchArtifact`, if that was turned on; see
  [Switchlet upgrade](../site-artifacts.md#switchlet-upgrade).
- **Releases are not signed.** The switch checks the declared SHA-256 digest
  of a switchlet release, and nothing else says who made it.
- The key is a file. A TPM-backed key is not implemented.
- OpenTelemetry tracing is not implemented.
