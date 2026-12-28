# Switchlet mode

In switchlet mode the agent on the switch fetches its configuration from
kube-apiserver, the way a kubelet does, instead of waiting for the manager to
push it over gRPC. The manager opens no connection to such a switch. The
design is in `docs/design/target-architecture-revised.md`, "The switchlet".
It is the default for new switches. The other way, push delivery, is deprecated
and removed in the next release; see [Moving a switch to the
switchlet](switchlet-migration.md).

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
- The agent with `--switchconfig-transactions` and the rollback watchdog.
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
  configDelivery: Switchlet   # set by the manager on a new Switch
```

If a Switch does not set the field, the manager sets it when it first sees the
Switch:

- to `Switchlet` on a new Switch;
- to `Push` on a Switch that a manager of an earlier release already handled.
  Push was the default then, and nothing was stored for it. Such a Switch has
  the finalizer `sonic.k8c.io/sonic-operator` or a `status.state`. An upgrade
  therefore never changes how an existing switch is delivered.

The CRD has no default, because kube-apiserver would also apply it to the
stored Switches of push delivery. Nothing dials a switch before the field is set.
`status.configDelivery` shows how the manager delivers to the switch. If the
field is removed later (`kubectl replace` with a manifest without it), the
manager sets it to that value again.

While a Switch is delivered by push, its condition `DeliverySupported` is `True`
with reason `PushDeprecated`, and the manager emits an event with the same
reason and logs a warning after each start.

The manager honours the field only while it runs with
`--enable-switchlet-delivery` (default `true`). Without the flag every
Switch is delivered by push, whatever the field says. A Switch that asks
for `Switchlet` then reports `SwitchletConnected` `False` with reason
`SwitchletDeliveryDisabled`.

With the flag, for a `Switchlet` switch the manager:

- never dials the agent. The shared client refuses with `ErrSwitchlet`,
  whatever controller asks for it;
- skips SwitchConfig delivery. It still compiles the SwitchConfig and copies
  `status.appliedGeneration` into the Switch status;
- sets `status.state` from the `SwitchletConnected` condition below, whatever
  the state was under push: `Ready` while the switchlet renews its Lease,
  `Pending` while the Lease is missing or was never renewed (the switch has
  not enrolled yet), while the manager has not watched the Lease long
  enough to tell (`LeaseObserving`) and while it has never been able to read
  it (`LeaseUnreadable`), and `Failed` once the Lease lapsed, the
  certificate expired, or the manager's own reads of the Lease failed for
  longer than a lease duration (`LeaseReadFailed`). Whether a generation was applied is reported by
  the SwitchConfig and `status.appliedSwitchConfigGeneration`, not by the
  state, as under push;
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
  Switch is dropped when the Switch is deleted, no longer delivered by
  its switchlet, or its Lease does not exist.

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
(`get` only), so apply `config/switchconfig` for a Switchlet switch. Without
it every Switchlet switch reports `LeaseUnreadable` with a `forbidden`
message.

The network and host objects (`SwitchVRF`, `SwitchVLAN` and so on) of a
`Switchlet` switch are compiled into its SwitchConfig, and the switchlet
applies the sections listed in [What it applies](#what-it-applies). Their own
controllers leave them alone: they do not dial the switch, write nothing and
add no finalizer. What the objects report is described in [Status of the
network and host objects](#status-of-the-network-and-host-objects). The push
path is unchanged for every other switch.

### Device facts

The manager reads the MAC address, SKU, firmware, ports and neighbors of a
push switch over gRPC. A switchlet reports them itself, in the status of its
own `SwitchConfig`, the only object besides its `SwitchCommand` and its Lease
that it may write:

- `status.device`: `macAddress`, `sku` and `firmwareVersion`;
- `status.interfaces[]`, one entry per port: `name` (the native name, such as
  `Ethernet0`), `adminState`, `operationalState`, `aliasName`, `macAddress`,
  `neighbor` (from LLDP) and `physicalPort` (false for all but the first
  interface of a broken-out port).

```sh
kubectl get switchconfig -n sonic-switches leaf-01 -o jsonpath='{.status.device}'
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
the last report stays, the agent logs why, and the switchlet retries after 5
seconds, doubling up to a minute.

**New switches.** The report does not need an applied generation. The compiler
writes a first, empty SwitchConfig for every Switch, the switchlet reports
into it once it enrolled, and the manager creates one `SwitchInterface` per
reported port, named as under push (`<switch>-eth<n>-<m>`), with
`spec.adminState` set to the state found. A Switch that is created with
`spec.paused: true` gets no SwitchConfig, and so no report, until the pause
is lifted.

**Limits.** A report holds at most 1024 ports, and at most 256 KiB for them;
beyond that the neighbors, then the aliases of the last ports are left out,
which the agent logs. Texts are cut (128 bytes for a neighbor's name) and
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

Update the CRDs and the manager before the agents. A cluster with the CRDs of
an earlier release drops the facts; the switchlet then tries again every ten
minutes.

### Status of the network and host objects

The manager reads nothing from a `Switchlet` switch, so it cannot observe a
single object there. `Ready`, `Synced` and the other conditions of a
`SwitchVRF`, `SwitchVLAN`, `SwitchSystem` and so on follow from what the
switchlet reports for the `SwitchConfig` generation that includes the object.
The SwitchConfig compiler writes them together with `Compiled` and `Applied`;
`--deliver-switchconfig` makes no difference. The manager needs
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
| `False` | a reason of the SwitchConfig, such as `SecretMissing`, `InvalidSpec`, `NotSupportedBySwitchlet` or `PushDeliveryState` | The switchlet does not apply the generation. |
| `False` | the reason of `Compiled`, such as `InvalidConfiguration`, `ConflictingClaim` or `NotRepresentable` | The object is not in the SwitchConfig. |
| `False` | `SwitchPaused`, `RolloutPending`, `SwitchConfigTooLarge` and other reasons of a held SwitchConfig | The object as it is declared now is held back. Objects that the hold does not touch keep the status of the generation the switch has. |
| `Unknown` | `ObserveNotReported` | The object has `managementPolicy: Observe`. The switchlet leaves its configuration alone and does not report it, so the object is neither written nor observed. This is not an error. |
| `Unknown` | `SwitchletNotConnected` | The switchlet is not connected. The message has the last known state. |
| `Unknown` | `SwitchletObserving` | The manager has just started and has not seen the switchlet renew its Lease yet. An object that was ready before stays ready meanwhile. |
| `Unknown` or `False` | `SwitchletRecoveryPending`, `SwitchletAuthorityPending` | The object has a [finalizer of push delivery](#finalizers-left-by-push-delivery). |

The other conditions and fields:

- `Synced`, `ConfigurationReady`, `PersistenceReady` and, on host objects,
  `RecoveryReady` are the same as `Ready`: the switchlet reports a generation
  only as a whole.
- `RuntimeReady` is never `True`. While `Ready` is `True`, it is `Unknown` with
  reason `RuntimeNotReported`: the switchlet checks the runtime of VRFs, L3
  interfaces, port channels, VLANs and host settings while it applies a
  generation, but does not report it per object. `runtimeVerified` stays false.
- `exists`, `configurationVerified` and `persistenceVerified` follow `Ready`.
  `status.observed`, a VLAN's `adoptionDigest` and a breakout's `mode` and
  `children` are empty: what push delivery observed is removed.
- A `SwitchVLAN` lists in `status.members` the members that the switchlet read
  back for the applied generation, and has no `exists` when it reported none.
- A `SwitchInterface` has these conditions in `status.portConfiguration`.
  `AdminPersistenceReady` stays `False` on a `Switchlet` switch.

A switchlet does not migrate the FRR mode, which is set when the switch is
provisioned: a `SwitchFRRMigration` is not in the SwitchConfig.

### Finalizers left by push delivery

An object written by push carries a finalizer that only a connection to the
switch can release: `sonic.k8c.io/network-recovery` on the network kinds,
with the operation recorded in the annotation `sonic.k8c.io/network-request`,
and `sonic.k8c.io/vlan-authority` on an authoritative `SwitchVLAN`. Such an
object exists on a `Switchlet` switch only if the switch was delivered by
push before: it was moved to `Switchlet`, or the manager ran without
`--enable-switchlet-delivery`. The manager never binds an object of a
`Switchlet` switch, so it adds neither finalizer there.

The manager does not dial a `Switchlet` switch to release these finalizers,
and it does not drop them either: only the switch knows whether the recorded
operation is still pending in its network journal, or whether it still holds
the VLAN's ownership. Removing the finalizer without asking the switch could
leave a pending operation, or ownership, that nothing in the cluster records
any more. So the finalizer stays, also on a deleted object, and the object
reports it without error retries:

- network kinds: `Ready`, `Synced` and the other conditions `Unknown` with
  reason `SwitchletRecoveryPending`;
- `SwitchVLAN`: `Ready` and `Synced` `False` with reason
  `SwitchletAuthorityPending`.

The message names the finalizer and the Switch. To release the finalizer,
either:

1. set `spec.configDelivery` of the Switch back to `Push`. The manager then
   recovers the recorded operation (or releases the VLAN authority) through
   the agent as before, and removes the finalizer; or
2. reprovision the switch, and then remove the finalizers with
   `kubectl sonic reprovision finalizers SWITCH`, which refuses while the
   cluster does not show that the switch enrolled again and holds no push
   records; see [Moving a switch to the
   switchlet](switchlet-migration.md#7-remove-the-finalizers-of-push-delivery).

Without `--enable-switchlet-delivery` recovery is unchanged.

## The agent

```sh
agent --switchlet --switchconfig-transactions \
  --transaction-journal-dir=... --network-journal-dir=... \
  --write-ceiling=base,network \
  --switchlet-serial-number=ABC1234567
```

| Flag | Default | Meaning |
|------|---------|---------|
| `--switchlet` | `false` | Run as switchlet. Every state-changing gRPC request is then refused with `FailedPrecondition`; see [gRPC in switchlet mode](#grpc-in-switchlet-mode). Without `--tls-cert-file` no gRPC server is started. |
| `--switchlet-bootstrap-file` | `/etc/sonic-operator/enrollment/bootstrap.json` | Bootstrap written by the ZTP script. Must be mode `0600`. |
| `--switchlet-credentials-dir` | `/var/lib/sonic-operator/switchlet` | Directory (mode `0700`, created by the operator) for the switch's private key and certificate. |
| `--switchlet-serial-number` | | Serial number the join token is bound to. |
| `--switchlet-mac-address` | | MAC address the join token is bound to. If empty, it is read from `--switchlet-mac-address-file`. |
| `--switchlet-mac-address-file` | `/sys/class/net/eth0/address` | File holding the MAC address. |
| `--switchlet-renew-certificate` | `true` | Rotate the certificate through the CSR API. |
| `--switchlet-commands` | `false` | Run the pending request of the switch's `SwitchCommand` and write the result to its status. See [Operator commands and kubectl sonic](switchcommand.md). |
| `--switchlet-command-output-bytes` | `65536` | Output kept of one command, at most 262144 bytes. |
| `--switchlet-command-record-dir` | `/host/sonic-operator-switchlet-commands` | Directory (mode `0700`, owned by the agent's user, created with its missing parents) for the switch's record of the `Reboot` requests it started. It must be on host storage that survives a reboot, a replacement of the agent and a change of the SONiC image: `/host`, not `/var/lib`, which is in the overlay of one image (earlier releases defaulted to `/var/lib/sonic-operator/switchlet-commands`; nothing is migrated). Mount it from the host at the same path when the agent runs in a container. No component of its path may be a symbolic link, and no parent may be writable by its group or everyone (unless sticky, like `/tmp`). Without a usable record no `Reboot` runs; a new record refuses every `Reboot` issued before it was created plus 1h2m, and every `Reboot` issued before the switchlet started plus 7 minutes is refused. The agent logs the path at startup, warns when there is no record and the directory does not exist (a container without the host directory mounted) or the default of earlier releases holds one, and warns loudly when it creates a new record. Two agents must not share the directory: a change of the record holds an `flock` on it, and an agent that cannot take it tries a new `Reboot` again later, or, after 30 seconds, refuses a `Reboot` it already marked `Running`; an agent that handles a `Reboot` holds an `flock` on `executed-requests.json.claim` until its result is written, and another agent that shares the directory leaves that `Reboot` alone meanwhile. See [Operator commands and kubectl sonic](switchcommand.md#the-switchs-record-of-executed-reboots). |

The write ceiling, the per-kind gates and observe-only mode apply to
switchlet generations exactly as they apply to gRPC requests.

### gRPC in switchlet mode

With `--switchlet` and `--tls-cert-file` the agent still serves gRPC, but
only the read-only requests: `GetDeviceInfo`, `ListInterfaces`,
`GetInterface`, `GetInterfaceNeighbor`, `ListPorts`, `GetVLAN`,
`GetVLANAuthority`, `GetPortBreakout`, `GetNetworkResource`, the host
service's `Get` and the artifact service's `GetCapabilities` and `Observe`.
Every other request (`EnsureNetworkResource`, `RecoverNetworkResource`,
`ApplySwitchConfig`, VLAN, VLAN authority, breakout, interface and
`SaveConfig` writes, host `Ensure` and `Confirm`, and the artifact writes) is
refused with `FailedPrecondition` and a message that starts with
`the agent runs as switchlet`, before any write gate or handler runs. A
request the agent does not classify as read-only, for example one added in
a later release, is refused too.

So a manager that still delivers the switch by push (it runs without
`--enable-switchlet-delivery`, or the Switch is `Push`) writes nothing next
to the switchlet and leaves no push-delivery record that would make the
switchlet refuse every generation with `PushDeliveryState`. Every
controller that writes to the switch reports the refusal as what it is, a
definite refusal with nothing written, with reason `SwitchletRefusesPush`,
and tries again every five minutes instead of with error backoff:

- the per-kind network objects (`SwitchVRF` and so on), on `Ready` and the
  other conditions, also for a refused recovery;
- SwitchConfig delivery: `Applied` on every object of the refused
  generation, and the SwitchConfig's `Configured`, `Running` and
  `Persisted` conditions are `False` with reason `SwitchletRefusesPush`.
  The refusal fails the round as a whole, also a delivery that carries
  only the generation's ownership claims (for the deletes of objects the
  generation dropped): the generation is not reported applied, no
  `appliedGeneration` is recorded, the switch's acceptance of the ownership
  is not recorded, and the generation is not reported as an unknown or
  pending outcome. `status.attemptedGeneration` counts the refused send
  and is not lowered (see [When a send counts as
  attempted](#when-a-send-counts-as-attempted)): the refusal is the
  answer to the call that could change the switch. Whether an earlier
  send of the same generation reached the switch cannot be told once its
  outcome was lost (a failed status write, a manager restart between the
  write before the send and the write of its outcome), and the agent may
  run as switchlet while the Switch says `Push`, in which case the
  switchlet applies the generation from its `SwitchConfig` anyway. A
  refusal is reported through the conditions only (reason
  `SwitchletRefusesPush`). The slow retry applies to the refused round
  only; the next round that is not refused retries with the ordinary
  backoff;
- `SwitchInterface` (`AdminPersistenceReady`), `SwitchVLAN` (additive and
  authoritative, `Ready` and `Synced`, also for the delete and the release
  of an authoritative VLAN, whose finalizer stays), `SwitchPortBreakout` (which is not
  left `Pending`), the host kinds (`SwitchManagement` and `SwitchSystem`)
  and `SwitchArtifact`, on `Ready` and their other conditions. What they
  read from the switch before the refused write stays in their status,
  also when the refused write is the confirmation of a host change over a
  fresh connection (`ConfirmHost`).

A refused write confirms nothing. `Ready` and `Synced` are never `True`
after a refused write, also when what the controller read before the
write already matches the declaration: for example a `SwitchPortBreakout`
whose port is already in the desired mode stays `Ready` `False` with
reason `SwitchletRefusesPush`, because only the agent's answer to the
adopt-only write confirms the adoption. No confirmed or owned state
(`ownerID`, `confirmedGeneration`, `appliedGeneration`) is recorded from a
refused write.
Set `spec.configDelivery: Switchlet` and run the manager with
`--enable-switchlet-delivery`, or run the agent without `--switchlet`.

#### When a send counts as attempted

The push delivery keeps one contract for `status.attemptedGeneration`:
it is at least N if and only if the manager may have issued a call for
generation N that can change the switch (`ApplySwitchConfig`), or found N
applied; it is never lowered. A round therefore first checks everything
that can stop it without contacting a handler: the Switch can be read,
the switch is not blocked as not transactional, a connection to the agent
opens, and the agent answers a read-only call (`GetDeviceInfo`) on that
connection. gRPC connects lazily, so only that answer proves the agent
reachable. Only then does the manager raise `attemptedGeneration` to N,
and the write is persisted before the `ApplySwitchConfig` call goes out:
if the write fails, nothing is sent. A failure after the write counts as
attempted, also a lost response (outcome unknown), a refusal by an agent
that runs as switchlet and an agent that does not serve
`ApplySwitchConfig`: those come from the call itself.

A round that provably sent nothing (no connection, no answer to the
read-only call, the Switch could not be read, a switch blocked as not
transactional) leaves `attemptedGeneration` unchanged; its conditions say
why nothing was applied. One unreachable switch and an ordinary edit of
its inputs therefore no longer pause the staged rollout: a generation
that never left the manager is read as never sent.

#### A refused send counts as sent for the staged rollout

Because `attemptedGeneration` counts every issued call and is never
lowered, the staged rollout (see [Staged rollout](/usage/staged-rollout))
reads a generation whose push was refused, or whose outcome is unknown,
as sent. For a push switch with `--deliver-switchconfig` this means:

- A released switch whose send was refused or whose outcome is unknown
  stays in its batch until it reports the generation applied, rolls it
  back, or the progress deadline passes (reason `DeadlineExceeded`). It
  does not leave its batch as "never sent". While it is in the batch, it
  holds back its MLAG peer and the other spines as any released switch
  does.
- If a newer revision is held for such a switch, the rollout pauses with
  reason `Superseded` and lists it in `status.rollout.stalled`, as for a
  generation that reached the switch and did not apply; resume the rollout
  to continue.
- The compiler does not treat the refused generation as unsent, so it is
  not held back as a change that still needs a release.

This is deliberate: a switch whose agent runs as switchlet while its
`spec.configDelivery` says `Push` applies the generation from its
`SwitchConfig` regardless of the refusal, and a send whose outcome was lost
may be applying. The rollout must keep tracking both. The refusal itself is
visible on the `SwitchConfig` (reason `SwitchletRefusesPush` on
`Configured`, `Running` and `Persisted`) and on the source objects. A
round that never got to the call (see above) is not counted.

Upgrading: the previous release stored the value that a refusal restored
in `status.attemptedGenerationBeforeSend`. The field is gone from the CRD;
kube-apiserver prunes a stored value on the next status write, and the
manager ignores it. A generation that the previous release restored to
"not attempted" stays so until its next send.

#### Agents without ApplySwitchConfig

`--deliver-switchconfig` needs an agent that serves `ApplySwitchConfig`,
that is an agent of the same release as the manager. An older agent
answers the call with gRPC `Unimplemented` before any handler runs: the
round applies and deletes nothing, and `Configured`, `Running` and
`Persisted` are `False` with reason `AgentLacksSwitchConfig` (not
`WriteOutcomeUnknown`), retried with the ordinary backoff until the agent
is upgraded. The `Unimplemented` answer comes from the call itself, so it
counts as attempted.

#### Ownership resent after a manager restart

The manager keeps in memory which generation's ownership claims the switch
accepted, and records in `status.ownershipAcceptedGeneration` the last
generation whose claims the agent accepted (it answered the delivery
without a generation error and did not report its ownership record lost).
After a restart it sends the claims of an applied generation once more (a
delivery of the ownership only). That is a resend only if
`ownershipAcceptedGeneration` names the generation: a generation applied
by a manager without `--switchconfig-ownership` has no accepted claims, and
its first ownership delivery is reported like any other round.

If a resend gets no answer, the generation stays applied: `Configured`,
`Running` and `Persisted` keep their state and the message names the
failed resend, which is retried with the ordinary backoff. No answer means
only: no connection to the agent (including no answer to the read-only
call that proves it reachable), the Switch could not be read, or the send
got no response at the transport level (gRPC `Unavailable`,
`DeadlineExceeded` or `Canceled`) so that its outcome is unknown.
Everything else is the switch's answer and is reported as such, not
`True`:

- a refusal by an agent that runs as switchlet (reason
  `SwitchletRefusesPush`);
- gRPC `Unimplemented` (reason `AgentLacksSwitchConfig`);
- an agent without its transaction engine under
  `--switchconfig-recovery-on-switch` (message `NotTransactional`), also
  in the following rounds, which the manager stops before any send;
- a resend the switch applied and asked to confirm whose confirmation
  could not be sent or got no response: the switch rolls it back at its
  deadline;
- a malformed response (wrong generation, no status) and any other gRPC
  error the agent returned;
- a failure of the generation.

A resend that carries an operator's confirmation of this generation
(`sonic.k8c.io/confirm-ownership`) is never treated as a harmless resend:
the switch may not have seen the confirmation.

Upgrading: a `SwitchConfig` written by the previous release has no
`ownershipAcceptedGeneration`. Until the switch answers one ownership
delivery after the upgrade, a resend that gets no answer reports the
generation's conditions `False` (reason `Failed`) instead of keeping them
`True`.

### What it does

1. **Enrollment.** If the credential directory holds no valid certificate
   for the bootstrap's identity, the switchlet generates an ECDSA P-256 key
   in `client.pem` (mode `0600`). It sends a request for that key with the
   join token to `POST /enroll` and polls for the certificate every 5
   seconds. The key never leaves the switch. The request is stored in
   `enrollment.csr` and every attempt sends the same bytes, also after the
   agent restarts: the provisioning server accepts a redeemed token again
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
   `metadata.name=<switch>`. This is all the per-switch Role allows. A
   deleted SwitchConfig is not an instruction to remove configuration.
3. **Apply.** Each new generation is translated into the same delivery the
   gRPC path receives and is applied through the same handler and transaction
   engine: snapshot, journal, arm, apply, verify, confirm, persist, report.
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
   agent dies) rolls the generation back and latches it. An outage of
   kube-apiserver also makes the write fail, but does not latch the
   generation; see
   [API outage during confirmation](#api-outage-during-confirmation).
5. **Report.** The switchlet patches `status` only when it differs, with
   the same UID and `resourceVersion` check. It sets
   `appliedGeneration`, `failedGeneration`, the `Configured`, `Running` and
   `Persisted` conditions, `supportedSchemaVersions` and `driver` (name,
   version, capabilities). It reports the [device facts](#device-facts)
   separately, at most once a minute.
6. **Heartbeat.** The switchlet renews the Lease `sonic-switches/<switch>`
   every 10 seconds (GET, then update; 40-second duration). It records the
   certificate expiry in the annotation
   `sonic.k8c.io/client-certificate-not-after`.
7. **Offline.** If kube-apiserver cannot be reached, the switch keeps the
   last applied generation and retries with backoff (2 seconds to 5
   minutes). It never reverts a confirmed configuration because the API is
   unreachable.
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

A generation with any other section (`breakouts`, which the [base
configuration](provisioning.md#port-breakouts) sets at first boot), with
`system.hostname`, or an ACL table with another stage
(`aclTables[<name>].stage Egress`) is refused as a whole with
reason `NotSupportedBySwitchlet`, and nothing of it is applied. The message
names each refused part. Records carry owner IDs derived from the kind and
key (`switchlet-<hash>`).

#### Ports

A port with `adminState`, `speed`, `mtu` or `fec` becomes one request, with
the rules of push delivery:

- `speed`, `mtu` and `fec` are **adopted, not changed**. They must equal what
  the switch is configured with. Another value rolls the generation back.
- `adminState` is **set** on the switch. A SwitchConfig holds it only for a
  `SwitchInterface` with the annotation `sonic.k8c.io/manage-admin-state`.
  Shutting down the port that carries the switch's path to kube-apiserver
  makes the generation unconfirmable, so it is rolled back.

A port that is listed only for its `vlans` is not owned. A port that a later
generation no longer lists keeps its configuration; only the record goes.

#### System and management

`system.ntp` and `system.snmp` become one request, `management` another. The
agent applies them as described in
[Delivery through SwitchConfig](/usage/host-resources#delivery-through-switchconfig):
a 120-second deadline for the generation, and a rollback of the tables, the
native files, the addresses, the routes and the MAC address. The agent needs
`host` in `--write-ceiling` and `--host-journal-dir`, and for the published
image `--host-unit-dir`. Without them the generation is not applied.

What differs from push delivery:

- **The management address can move.** Push delivery refuses a change that
  removes the switch's agent address, because it confirms by reaching the
  switch there. The switchlet confirms by writing its status to kube-apiserver
  over a new connection, so any change after which the switch still reaches
  kube-apiserver is kept, and any other is rolled back. An address change that
  is kept can still make the switch unreachable for you.
- **A changed Secret value is a new generation.** After an SNMP community or
  passphrase changes under the same key, the switchlet applies it like any
  other change; see [Changed Secret values](#changed-secret-values).
- **Settings of push delivery are not taken over.** The switch's host record
  (`--host-journal-dir`) keeps the object that set `system` or `management`,
  also after that object is deleted. A generation that sets them on a switch
  with such a record is rolled back (`claimed by another object`). Reprovision
  the switch.

`system.frrMode` is **checked, not changed**. Before the generation is
applied, the switchlet compares it with `docker_routing_config_mode` and
`frr_mgmt_framework_config` of `DEVICE_METADATA|localhost` in CONFIG_DB.
If the switch is configured for another mode, or the two fields contradict
each other, nothing is applied and `Configured` is `False` with reason
`RoutingModeMismatch`. The switchlet looks again every 5 minutes. Provision
the switch with the mode the SwitchConfig names. The refusal holds back the
whole generation, also changes that have nothing to do with routing; what the
switch runs stays as it is.

The compiler takes the mode from the first of these that applies:

1. A managed `SwitchFRRMigration`, once it is approved. Until then no mode is
   named.
2. `spec.baseConfiguration.frrMode` of the Switch (see
   [Base configuration](provisioning.md#base-configuration)), if the switch has
   `configDelivery: Switchlet` and its SwitchConfig contains BGP. A switch
   without BGP runs in either mode.

Otherwise `frrMode` is empty and the mode is not checked: BGP on a switch in
another mode then fails while it is applied, and the generation is rolled back.

SNMP credentials are sent only to the agent's own transaction engine. They
are never in the status, in a log, or in the output of `kubectl sonic diff`.

#### ACLs, QoS and buffers

Each part becomes the request push delivery sends for the matching object,
and the agent checks, verifies and rolls it back in the same way:

| SwitchConfig | Request |
|---|---|
| `aclTables[]` | `ACLPolicy`, and `ACLBinding` when `interfaces` is not empty |
| `qos.maps[]`, `qos.schedulers[]` | `QoSMap`, `Scheduler` |
| `ports[].qos` | `QoSBinding` |
| `buffers.pools[]`, `buffers.profiles[]` | `BufferPool`, `BufferProfile` |
| `ports[].buffers.priorityGroups[]`, `ports[].buffers.queues[]` | `BufferPG`, `BufferQueue` |

- The agent needs `traffic-policy` in `--write-ceiling`, for example
  `base,network,traffic-policy`. Without it the generation is not applied.
- The limits of the kinds apply here too: see
  [ACL and QoS traffic policy](/usage/traffic-policy) and
  [Buffers](/usage/buffers). In particular, the rules of a bound ACL cannot
  change, and the agent refuses QoS bindings and buffer writes when the
  switch's SONiC build does not provide the evidence it needs. A refused
  request rolls the whole generation back.
- The agent writes ingress ACLs only, so an egress table is refused before
  anything is applied.
- A routed port, or a member of a port channel, cannot have ACL, QoS or buffer
  rows of its own. Rows of other ports do not matter. See
  [Coexistence with other configuration](/usage/lag-l3-mappings#coexistence-with-other-configuration).

#### MLAG

A switchlet cannot see its peer, so MLAG is applied in steps. The manager
compares both sides, both switchlets check their own switch, and the manager
then releases one switch after the other. You only create the two
`SwitchMLAG` objects; see
[MLAG with switchlet delivery](redundancy.md#mlag-with-switchlet-delivery) for
what the manager requires and reports.

What the switchlet does depends on `spec.mlag.mode`:

- **`CheckOnly`, or no mode.** Nothing is written, deleted or claimed. MLAG
  configuration that the switch already has stays as it is. With a `checkID`,
  the switchlet runs the agent's checks and reports in `status.mlag`. The rest
  of the generation is applied whatever the check says.
- **`Apply`.** The section becomes one request, the one push delivery sends.
  The agent repeats its checks before it writes. If they fail, the whole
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
| `ConfigurationConflict` | The section would change or remove MLAG configuration the switch has. The agent only adds to it |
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
access VLAN, `tagged` for each VLAN ID in a tagged range. The request is
byte for byte the one the manager's push delivery sends for a `SwitchVLAN`
with the same VLAN, members and policies
(`{"vlanID":10,"reconcilePolicy":"Additive","members":[...]}`); only its
owner differs, `switchlet-<hash>` of `VLAN|<id>/<SwitchVLAN UID>` instead of
the UID itself. All VLAN requests go through the transaction engine with
the rest of the generation: verified, confirmed by the status write, and
rolled back otherwise. As with push delivery, observed `VLAN` keys in
`spec.ownership.observed` are not sent, because delivered kinds own fields
of VLAN keys.

A VLAN that `spec.vlans` lists and `spec.ownership.observed` names gets no VLAN
request: it is listed only for its `l2vni` or `dhcpRelay`. The compiler marks
it so when the VLAN has an `Observe` `SwitchVLAN` or none that it manages. The
VLAN must then exist on the switch.

VLAN requests come before the VLAN interfaces, so that one generation can
create both. Push delivery sends them later and needs several rounds.

A member that names a VLAN ID not in `spec.vlans`, a port that lists a VLAN
twice (also untagged and tagged), or an invalid range is refused with reason
`InvalidSpec`.

What differs from push delivery:

- **The owner of a VLAN is its `SwitchVLAN`.** The SwitchConfig carries the
  policies and the UID of the `SwitchVLAN` (`spec.vlans[].reconcilePolicy`,
  `deletionPolicy`, `ownerID`). `Owned` and `Delete` then do what
  [push delivery does](/usage/vlans#removing-members-owned): only members and
  VLANs that this switch added for that `SwitchVLAN` are removed. A missing
  policy means `Additive` and `Orphan`. `Delete` also needs the agent flag
  `--switchconfig-ownership-file`. A switchlet that cannot do what a
  `SwitchVLAN` asks for is reported in its
  [`Downgraded` condition](/usage/vlans#owned-on-a-switchlet-switch-the-downgraded-condition).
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
- **Authoritative VLANs are refused.** An authoritative `SwitchVLAN` uses
  its own RPC (`ReconcileVLANAuthority`), outside the generation (#177).
  The compiler leaves it out of the SwitchConfig (`NotRepresentable`), the
  switchlet never sends `Authoritative`, and the agent refuses a VLAN
  request for a VLAN that holds authoritative ownership on the switch, so
  that generation is not applied.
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

Since VLAN is now a kind the switchlet writes, a switch whose network
journal holds VLAN records of the push delivery (owned by `SwitchVLAN`
UIDs) is refused with `PushDeliveryState`, like the other kinds below.
Before, such records were protected by a kind claim and left alone.

For VLAN records there is a lighter way than reprovisioning:

1. Set `spec.configDelivery` of the Switch back to `Push`, and wait until
   its SwitchConfig is applied by push.
2. Set `deletionPolicy: Orphan` on each of its `SwitchVLAN`s, wait until
   that generation is applied, and delete them. The generation that drops
   their claims removes the records and leaves the VLANs on the switch.
3. Set `spec.configDelivery` to `Switchlet` again. If records are left,
   the switchlet reports `PushDeliveryState` again, and its message names
   the remaining claims (`VLAN/<uid>`).
4. Create the `SwitchVLAN`s again. The switchlet adopts the VLANs and their
   members as they are, and records only what it adds.

This needs `--switchconfig-ownership` on the manager (and
`--switchconfig-ownership-file` on the agent): without ownership a
generation never drops a claim, and the records stay.

#### VXLAN, EVPN and DHCP relay

`vxlan`, `vlans[].l2vni`, `evpnPeers` and `vlans[].dhcpRelay` become the
requests that push delivery sends for a `SwitchVXLANTunnel`, `SwitchVLANVNI`,
`SwitchEVPN`, `SwitchEVPNPeer` and `SwitchDHCPRelay`. The agent needs
`redundancy` in `--write-ceiling` for all but the relay. The checks and the
order of [EVPN/VXLAN](/usage/evpn-vxlan#deployment-order) apply.

**Peers come up last.** A generation can create BGP and EVPN peers with
`adminState: Up`, also the first one of a new or reinstalled switch. A session
must never run without its filters and limits, so the agent applies such a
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
  limits, remote ASN, local address), or an EVPN peer added to an enabled BGP
  peer;
- a change to `bgp`, such as `prefixes`, while a peer of the instance is
  enabled;
- a first `SwitchEVPN` in state `Up`, or a new L2VNI once EVPN is advertised,
  while any BGP peer is enabled. A new L2VNI must also be one of the mappings
  that the advertisement was applied with.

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
Push delivery sends at most 8 EVPN entries at once and the rest later; the
switchlet sends the whole generation. It therefore refuses, with reason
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
relays are checked one at a time too, but have no limit, as in push delivery. A
generation that still runs out of time is rolled back.

**Not removed.** An EVPN advertisement, an EVPN peer or a relay that a later
generation no longer lists stays on the switch, as in push delivery. Set peers
to `Down` before you remove them. Mappings added to an advertisement that is
already applied are refused by the agent and the generation is rolled back.

#### Push-delivery state

A switch whose journals hold records written by the manager's push delivery
is refused with reason `PushDeliveryState`. The switchlet does not take over
a pushed switch: reinstall it, see [Moving a switch to the
switchlet](switchlet-migration.md).

The switchlet looks at the network journal and at the ownership record, for
the kinds it applies. It does not look at the VLAN authority and breakout
journals, nor report records of kinds it does not apply. It also does not look
when the engine's journal says that the current generation of the same
SwitchConfig object is applied already. A SwitchConfig that was deleted and
created again is always checked.

Referenced Secret keys are read from the switch's own Secret
`sonic-switches/<switch>`. A Secret or key that does not exist is reported
as `SecretMissing`. Any other error reading the Secret (kube-apiserver
unavailable, a timeout, `403`) is retried with backoff and does not change
the status.

#### Changed Secret values

The SwitchConfig names the keys of the switch's Secret, not their values. So
that a changed value reaches the switch, the compiler counts the changes in
`spec.secretRevision`:

- The compiler polls the Secrets that the device objects refer to every 30
  seconds and copies the values into `sonic-switches/<switch>`. When a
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
- The switchlet does not watch its Secret. Editing `sonic-switches/<switch>`
  by hand applies nothing by itself: the compiler puts the referenced value
  back, with a new generation. Deleting that Secret also produces one.
- A value that changed before the manager was upgraded to a version with
  `spec.secretRevision` is not noticed. It is applied with the next
  generation. Apply the CRDs before the manager, or the count is dropped.

Push delivery does not use the count and leaves `spec.secretRevision` as it
is.

#### BGP passwords

`bgpPeers[].passwordSecretKey` is refused as `NotSupportedBySwitchlet`, and
nothing of the generation is applied. The field is reserved: `SwitchBGPPeer`
has no password field, so the compiler never sets it, and the agent's BGP
backend cannot write a password, with push delivery either. A password that is
set on the switch by hand is not owned by the operator.

### Lost ownership record

With `--switchconfig-ownership-file`, a switch that lost its ownership
record deletes nothing and reports `Configured` with reason
`OwnershipUnknown` on every pass. The message names the annotation that
confirms the claims of the applied generation, for example
`sonic.k8c.io/confirm-ownership=4`. The switchlet then sends that generation
once more with the confirmation, and the agent records its claims.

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

- The agent logs it. While kube-apiserver is unreachable, status cannot be
  written. Once it is reachable, and before the generation is applied again,
  `Configured` turns `False` with reason `Inconclusive` and the attempt's
  number.
- The switchlet retries with its usual backoff (2 seconds to 5 minutes), so
  after a long outage it can take up to 5 minutes until the generation is
  applied.
- At most 3 attempts are made: if the third is not confirmed either, the
  generation is latched. The count is kept in the transaction journal and survives an
  agent restart. It is one count with the attempts that an agent restart, a
  reboot or a switch that was not ready ended, each of which keeps its own
  limit (2 for restarts and reboots, 5 for not ready), so a mix of them can
  latch earlier. To apply a latched generation again, change the
  SwitchConfig.

A rollback by the watchdog latches as before, and so does a deadline that
passed while the agent was not running: neither can check kube-apiserver.

### Kept configuration of dropped objects

With `--switchconfig-ownership-file`, a generation that drops an object
deletes its configuration, except where the switch does not or cannot (see
[Ownership and deletes](agent.md#ownership-and-deletes)). The generation is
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

Without the ownership record, the agent never deletes and does not report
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
as the new identity with its existing key, without an agent restart. It
reads the bootstrap (with the same `0600` checks as at start) every minute
and at once when kube-apiserver refuses a request with `401` or `403`, and
re-enrolls only if the bootstrap names a newer identity of the same
switch. Identities are `switch:<name>:<tag>:<generation>`, the tag taken
from the Switch object's UID:

- a newer generation of the same object re-enrolls;
- the same or an earlier generation is a stale bootstrap (an earlier ZTP
  run, a restored file). It is logged and ignored, also at agent start, so
  that it can neither replace a newer identity nor block the start on a
  spent join token;
- another object of the same name (the Switch was deleted and created
  again) cannot be ordered against the certificate's identity. The
  switchlet keeps its certificate while kube-apiserver accepts it and
  re-enrolls once kube-apiserver refuses it (see below);
- a bootstrap for another switch name is logged and needs an agent restart.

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
Re-enrolling changes only the certificate: the transaction engine keeps its
applied generation, so nothing is applied again or reverted. From then on
the switchlet renews its Lease and requests renewals as the new identity.
This needs `--switchlet-renew-certificate` (default `true`), like
re-enrollment after expiry.

At agent start the switchlet enrolls before it starts when the bootstrap
names a newer provisioning generation than its certificate (or another
Switch object, with `--switchlet-renew-certificate=false`), although the
certificate is still valid: the newer generation revoked it. It does not
start until that enrollment succeeds: it applies no configuration and
does not renew its Lease, and the switch keeps its last applied
configuration. Every failed attempt is logged with its error, and at the
first failure and then every 5 minutes the agent logs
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
- **`HostService.Get` can run host recovery.** The switchlet serves
  `HostService.Get` as a read RPC. With the fleet host recovery
  installation, the agent binds its host recovery engine at start; if the
  installation was not ready then, the next `HostService.Get` binds it, and
  binding rolls back an expired pending host transaction from the host
  journal (`RecoverExpired`). That is local recovery of a transaction the
  agent recorded earlier, not a write the caller requests, and it predates
  switchlet mode.
- **The watchdog and the artifact supervisor need a ZTP run to be upgraded.**
  Once a switchlet was upgraded from the cluster, its write ceiling changes
  only with a reinstallation of SONiC. The switchlet itself is upgraded through a `SwitchArtifact`, if that was turned on; see
  [Switchlet upgrade](../site-artifacts.md#switchlet-upgrade).
- **Releases are not signed.** The switch checks the declared SHA-256 digest
  of a switchlet release, and nothing else says who made it.
- The key is a file. A TPM-backed key is not implemented.
- OpenTelemetry tracing is not implemented.
