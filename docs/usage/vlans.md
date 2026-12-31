# Layer-2 VLANs

Use `SwitchVLAN` to manage a Layer-2 VLAN and its member ports on a
switch. By default, management is additive: the operator adds what you declare
and never removes anything else.

`SwitchVLAN` is a cluster-scoped resource describing one VLAN on one `Switch`.
It supports VLAN IDs 1-4094 and explicit canonical SONiC Ethernet members, such
as `Ethernet0` or `Ethernet129`, and `PortChannel` interfaces. Aliases,
abstract handles and `Ethernet00` are not accepted in the desired member list. Every
member requires `taggingMode: tagged` or `taggingMode: untagged`.

This feature manages Layer-2 configuration only. It does **not** configure VLAN
IP addresses, SVIs, DHCP relay, routing, or dataplane health checks.

`reconcilePolicy` defaults to `Additive`; the additive behavior below remains the
default. `Owned` also removes members the operator added itself; see [Removing members](#removing-members-owned).
`deletionPolicy` defaults to `Orphan`.

## Observe

`managementPolicy` defaults to `Observe`: the object describes the VLAN and
nothing is written for it. The switchlet leaves the VLAN alone and does not report
it (`Ready` is `Unknown`, reason `ObserveNotReported`). Use
`kubectl sonic show <switch> vlan` to see what the switch has.

```yaml
apiVersion: sonic.k8c.io/v1alpha1
kind: SwitchVLAN
metadata:
  name: switch-sample-vlan100
spec:
  switchRef:
    name: switch-sample
  vlanID: 100
  managementPolicy: Observe
  members:
    - interfaceName: Ethernet0
      taggingMode: untagged
    - interfaceName: Ethernet129
      taggingMode: untagged
```

## Read status

```sh
kubectl get switchvlans
kubectl get switchvlan switch-sample-vlan100 -o yaml
```

The conditions, `status.exists` and `status.members` follow from [what the
switchlet reports](switchlet.md#status-of-the-network-and-host-objects) for the
generation that includes the VLAN:

- `Ready=True` means the VLAN is configured as declared, verified and saved. It
  does not imply link, forwarding, or end-to-end connectivity.
- `status.members` has the members that the switchlet read back, including
  members that the spec does not list.
- An absent `status.exists` means that existence is not known. It is not proof of
  absence.

Both conditions carry `observedGeneration`. Do not treat a condition from an
older generation as confirmation of the current spec.

## Manage

A VLAN is written if

1. the object has `managementPolicy: Manage`, and
2. the switchlet has both groups `base` and `network` in its
   [write ceiling](/usage/switchlet-reference), which is the default of a switch that ZTP
   installs.

VLANs are part of the switch's [SwitchConfig](/concepts/resources) generation,
which the switchlet applies as one transaction: it checks that the VLANs are in
effect (CONFIG_DB and APPL_DB), saves only after the confirmation over a new
connection to kube-apiserver, and otherwise rolls everything back. VLAN changes
wait for their batch in a [staged rollout](/usage/staged-rollout).

The switchlet refuses unknown ports, members of a port channel, routed interfaces,
and a second untagged VLAN on a port. Existing tagging modes are never silently
replaced: if `Ethernet0` is already tagged and the spec requests untagged, the
generation is rolled back.

## Removing members: `Owned`

| `reconcilePolicy` | Removes |
| --- | --- |
| `Additive` (default) | nothing |
| `Owned` | members that the operator added for this `SwitchVLAN` and that the spec no longer lists |

- A member that was on the switch before the operator managed the VLAN, or that
  someone else added, is never removed, also when the spec listed it for a while.
  To let the operator remove it, [claim the VLAN](#claiming-an-adopted-vlan).
- A member whose tagging mode someone changed on the switch is no longer the
  operator's and stays.
- To change a tagging mode, first remove the member, wait for `Ready=True`,
  then add it again. SONiC does not change the mode of an existing member.
- To move an untagged port to another VLAN, drop it from one `Owned`
  `SwitchVLAN` and add it untagged to the other. A generation that carries both
  changes is applied in order: the switchlet writes the removal first and adds the
  port to its new VLAN only once SONiC took it out of the old one (APPL_DB), and
  a rollback moves it back in the same order. If SONiC does not take it out
  within 15 seconds, the generation fails and is rolled back.
- With `deletionPolicy: Orphan` (the default), deleting the `SwitchVLAN` leaves
  the VLAN and its members on the switch.
- With `deletionPolicy: Delete`, deleting the `SwitchVLAN` removes the members
  and the VLAN that the operator added. See
  [Deleting the VLAN](#deleting-the-vlan-deletionpolicy-delete).
- A `SwitchVLAN` that is deleted and created again has a new UID and never
  inherits members; see [VLANs in the switchlet](switchlet.md#vlans).

### The `Held` condition

`Compiled=False` has two causes that need different actions. `Held` tells them apart:

| `Held` | Meaning | What to do |
| --- | --- | --- |
| `True` | The whole `SwitchConfig` of the switch is held back. The reason and message are those of the hold, for example `SwitchConfigTooLarge`, `SecretReadFailed`, `SwitchPaused` or `RolloutPending`. During a pause or a staged rollout, `Compiled` stays `True`. A pause that was set after the change was written to the `SwitchConfig` does not set `Held`: look at `spec.paused` of the `Switch`. | Fix the cause on the switch, or wait for the rollout. The `SwitchVLAN` itself is fine. |
| `False` | This `SwitchVLAN` is left out of the `SwitchConfig`, for the reason of `Compiled`. | Change this `SwitchVLAN`, or the object it conflicts with. |
| absent | Neither. | |

### The `Downgraded` condition

A switchlet reports
in `SwitchConfig.status.driver.capabilities` that it applies `Owned` and
`deletionPolicy: Delete`. A `SwitchVLAN` in
`Manage` with `reconcilePolicy: Owned` that asks for more than the switchlet
reports gets the condition `Downgraded=True`:

| Reason | Missing capability | Not in effect |
| --- | --- | --- |
| `SwitchletAdditive` | `vlan-ownership`: a switchlet that predates this, or that never reported | `Owned`: a removed member stays on the switch. With `deletionPolicy: Delete`, so do the VLAN and its members |
| `SwitchletNoDeletion` | `vlan-deletion`: the switchlet runs without `--switchconfig-ownership-file` | `deletionPolicy: Delete`: the VLAN and its members stay when the `SwitchVLAN` is deleted |

The message names the switch and the remedy: upgrade the switchlet, set the flag, or
remove the members on the switch by hand.

```sh
kubectl get switchvlans -o custom-columns='NAME:.metadata.name,DOWNGRADED:.status.conditions[?(@.type=="Downgraded")].message'
```

The condition does not change `Compiled`, `Applied` or `Ready`. It is removed once
the switchlet reports the capability, the policy is `Additive`, or the `SwitchVLAN` is in `Observe`. `SwitchVLAN`s that a `Subnet`
produces are `Owned` when the switchlet reports `vlan-ownership`, and `Additive`
otherwise.

### Deleting the VLAN: `deletionPolicy: Delete`

`deletionPolicy: Delete` takes effect together with `Owned`, and needs the switchlet
flag `--switchconfig-ownership-file`, which the ZTP installation sets.

When the `SwitchVLAN` is deleted, the next generation of the switch drops its
claim, and the switch removes, in that generation's transaction:

- each member that the operator added for this `SwitchVLAN` and that is still
  on the switch with the tagging mode it was added with;
- the VLAN itself, if the operator created it and its row holds nothing but its
  `vlanid`.

The VLAN is deleted only when every other row of CONFIG_DB that names it is a
member that the same delete removes. The switchlet looks for the VLAN's name in any
key, field name or value, in its usual forms (`Vlan100`, `intfVlan100`,
`map_1010_Vlan100`, `vlan-100`, `vlan.100`, `vlan:100`, `vlan=100`), also as an
end of a range (`Vlan50-Vlan200`, `Vlan50-200`). It looks for the bare number,
alone, in a list or in a range (`100`, `10,100`, `[1-200]`, `1..200`, `1:200`,
`1 - 200`), in fields such as MSTP's `vlan@`, an ACL rule's `VLAN_ID`, `pvid`
or `vid`, and in the key and every value of a table whose name contains `VLAN`.
IP and MAC addresses are not read as numbers, nor are fields such as `mtu` or
`admin_status` of those tables. A name followed by a smaller number
(`Vlan100-2`, `Vlan100 - 3rd floor`) still counts, and so does a range directly
after a letter (`x50-100`). It errs on the side of finding
too much. If any such row is not one of the members the delete removes, or
someone changed the VLAN's row or a member's tagging mode, the delete is
blocked. It fails closed: nothing is written, the claim stays, and the
`SwitchConfig` reports it as blocked in its status, naming up to ten of the rows.
The rest of the generation is applied as usual.

- A row of another claim of the operator (for example the VLAN interface of an
  `L3Interface`) blocks the delete until that claim is gone. When both objects
  are deleted together, the generation deletes the VLAN interface first and the
  VLAN after it. The VLAN interface is not deleted while the VLAN's row holds
  layer-3 settings of someone else (for example `dhcp_servers`,
  `dhcpv6_servers` or `proxy_arp`): only `vlanid`, `mtu`, `admin_status`,
  `description` and `members@` do not depend on it.
- For any other row (a member someone else added, a VLAN interface, an L2VNI
  mapping, a DHCP relay, an MSTP instance, an ACL rule), remove the reference,
  or delete the VLAN by hand.

A blocked claim is tried again with each later generation that the switch
applies; a generation that is applied once is not applied again by itself. To
retry after fixing the switch, make a change that the switch's `SwitchConfig`
carries, for example to the spec of any device object delivered to that
switch: the manager compiles a new generation, and its transaction tries the
delete again.

A VLAN that was there before the operator managed it is not deleted; only the
members the operator added to it go. [Claim the VLAN](#claiming-an-adopted-vlan)
to have it deleted too.

Before it writes anything, the switchlet also checks that SONiC has caught up with
the VLAN: if APPL_DB still holds a member of it that CONFIG_DB no longer lists,
the delete is blocked the same way. Then it removes the members, and deletes the
VLAN only after SONiC took them out (APPL_DB). If SONiC does not within 15
seconds, or a writer that does not take the switchlet's locks adds a reference in
between, the generation is rolled back as not ready, which puts back everything
the delete removed, and it is applied again (up to the transaction's
`MaxNotReady` attempts, five by default). An attempt that then finds the new
reference is blocked before it writes.

If SONiC keeps failing to take the members out (for example `vlanmgrd` hangs),
the generation is latched as failed after those attempts. The rollback puts the
members back in CONFIG_DB only: a member that `vlanmgrd` took out before it hung
is not in APPL_DB again until SONiC processes CONFIG_DB again. The way out is on
the switch:

1. Remove the members and the VLAN by hand: `config vlan member del <vlanid>
   <port>` for each member, then `config vlan del <vlanid>` (for example
   `config vlan member del 100 Ethernet0`, `config vlan del 100`). The next generation
   finds nothing left that the operator owns and releases the claim.
2. Only if that does not help, restart SONiC's switch state service
   (`systemctl restart swss`, which restarts `vlanmgrd`). **This takes down the
   data plane of the whole switch** until the service is back, and restarts the
   services that depend on it.

Ownership of a row ends once the switchlet has seen it missing, in an observation
outside a transaction in flight, while CONFIG_DB is initialized
(`CONFIG_DB_INITIALIZED` is `1`: a config reload sets it only once CONFIG_DB is
loaded again, so a reload does not end ownership). If someone deletes the VLAN
or one of the operator's members and creates it again, and the switchlet saw it
missing that way in between, the row is theirs: a later delete leaves it. If
the `SwitchVLAN` still lists it, the next generation that writes it owns it
again. A row deleted and created again between two observations stays the
operator's.

The `SwitchVLAN` itself is gone at once (it has no finalizer for this); the
switch removes the VLAN with the generation after that. With `Additive`,
`deletionPolicy: Delete` has no effect.

### Claiming an adopted VLAN

A VLAN that was on the switch before its `SwitchVLAN` is adopted: the operator
checks it, but removes neither the VLAN nor the members that were there. To
remove them through Kubernetes later, take full ownership once:

```sh
kubectl sonic claim switch-sample 100         # prints what would be claimed
kubectl sonic claim switch-sample 100 --yes
```

The claim changes no configuration. The switch records the VLAN and all of its
members as owned by the `SwitchVLAN`. From then on `reconcilePolicy: Owned` and
`deletionPolicy: Delete` apply to them as if the operator had added them. The
claim itself is possible with any policy, and has no effect on the switch while
the policies are `Additive` and `Orphan`. Without a claim, nothing changes for
adopted VLANs.

The claim names the `SwitchVLAN` by its UID, and the members it lists. The switch
refuses it, with the reason `NotClaimable`, and records nothing, unless all of
these agree at the moment it writes the record:

- the members in the claim,
- the generation of the `SwitchConfig` that the switch applied last, which must
  have the VLAN for this same `SwitchVLAN`, not for one created again since,
- the VLAN and its members in CONFIG_DB, with their tagging modes and with no
  other field. A VLAN whose row has, for example, `dhcp_servers` cannot be
  claimed, unless another object of the operator manages that field.

The message names what differs. Change the `SwitchVLAN` or the switch until they
agree, wait for `Ready=True` and claim again.

- A member that someone adds by hand after the claim is not the operator's. It is
  not removed, and it blocks the delete of the VLAN. To take it over too, add it
  to the `SwitchVLAN` and claim the VLAN again.
- A claim can be repeated. It says so if everything is owned already.
- The call without `--yes` and the one with it are independent. With `--yes`, the
  command reads the `SwitchVLAN` again, prints it and claims what it lists then,
  so a change in between is not refused. Compare the two outputs if others may
  edit the `SwitchVLAN`.
- Several VLANs in one command are claimed together, or none of them is.
- There is no command that undoes a claim. To give the VLAN up without removing
  it, set `reconcilePolicy: Additive` and `deletionPolicy: Orphan`, wait for
  `Ready=True`, and then delete the `SwitchVLAN`.
- Ownership ends as described above when a claimed row is deleted on the switch.
- The switchlet must report the capability `vlan-claim`: it runs with
  `--switchlet-commands` and `--switchconfig-ownership-file`. `kubectl sonic claim`
  issues nothing for a switchlet that does not.

Only VLANs can be claimed, not VLAN interfaces or static routes. See
[Claiming adopted VLANs](switchcommand.md#claiming-adopted-vlans) for the command,
and [Access for claims](switchcommand.md#access-for-claims) for who may run it.

### Downgrading the switchlet

A switchlet older than `deletionPolicy` cannot read a network journal or a
transaction snapshot that records `deletion_policy`: it refuses it, and network
operations and the rollback of a transaction in flight fail (closed, as for
`port_layout`). To downgrade:

1. Set `deletionPolicy: Orphan` on every `SwitchVLAN` of the switch. A change of the policy alone is a new generation, which records no policy.
2. Wait until the switch's `SwitchConfig` reports that generation confirmed.
3. Downgrade the switchlet while no transaction is in flight.

## Ownership and migration

Only one CR may claim a given `switchRef.name` and `vlanID`, including Observe
resources. A competing claim fails closed; neither policy grants precedence.
Remove the unwanted CR before proceeding. Terminating claims still block until
they disappear.

`switchRef` and `vlanID` are immutable. To move to another switch or VLAN, create
a separate Observe resource for the new target and check its status. To
rename a resource for the same target, first delete the old CR to avoid competing
claims, then create the replacement in Observe mode. Check status before any
later switch to Manage.

Under the `Additive` policy there is no pruning and no cleanup when the object is
deleted. Removing a member from spec stops requiring it; it does **not** remove
that member from SONiC. Deleting the object leaves the VLAN and all memberships
intact. Use `Owned` to remove what the operator added, and a
[claim](#claiming-an-adopted-vlan) to include what was there before.
