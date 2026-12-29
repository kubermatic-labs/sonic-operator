# MLAG and L2 EVPN/VXLAN resources

Five cluster-scoped resources manage MLAG pairs and L2 EVPN/VXLAN overlays: `SwitchMLAG`, `SwitchVXLANTunnel`, `SwitchVLANVNI`, `SwitchEVPN` and `SwitchEVPNPeer`. This page covers all but `SwitchEVPN`, which is described in [EVPN/VXLAN](evpn-vxlan.md).

See the [Observe-only samples](../../config/samples/redundancy.yaml) for complete examples. The samples are validated against the generated CRDs in envtest.

## Requirements

| Component | Requirement |
| --- | --- |
| Resource | `managementPolicy: Manage` |
| Switchlet | `network` and `redundancy` in its [write ceiling](/usage/switchlet-reference) |

Deleting a `SwitchMLAG`, a `SwitchEVPN` or a `SwitchEVPNPeer` keeps its
configuration on the switch.

## MLAG

### Spec

| Field | Rules |
| --- | --- |
| `peerSwitchRef.name` | Peer Switch. Immutable. |
| `domainID` | 1–4095. Immutable. |
| `localAddress`, `peerAddress` | Distinct unicast IPv4 addresses |
| `peerLink` | `PortChannelN`; cannot also be a member |
| `members` | Non-empty list of `PortChannelN` |
| `keepaliveInterval` | Seconds, 1–60, default 1 |
| `sessionTimeout` | Seconds, 2–3600, default 30; at least 3 × `keepaliveInterval` |

The local `switchRef` is also immutable.

### Reciprocal checks

You create one `SwitchMLAG` per switch in the pair. The manager requires:

- both `Switch` objects exist and are different switches;
- matching domains and timers, reversed addresses and reciprocal switch references;
- both MLAG resources set to `Manage`;
- no competing claims.

### What the switch checks

The switchlet takes MLAG only with evidence of the running consumers, existing
peer-link and member port channels, the local address and a data-plane path to the
peer address:

- The management interface `eth0` cannot be an MLAG member or the keepalive path.
- Readiness requires actual daemon, STATE_DB and teamd evidence. It is never
  inferred from CONFIG_DB.
- It requires a separately reviewed consumer manifest. No fingerprints are shipped
  in the repository.

The native read-only backend has been tested on a three-switch setup, including failure and recovery observations. See [native MLAG verification](mlag.md) for the manifest contract, results, the peer-link failure limitation and the cleanup-order finding.

### How MLAG is applied

A switch cannot see its peer, and the manager connects to neither. So MLAG is
applied in steps:

1. **The manager compares the pair**: the same requirements as [Reciprocal checks](#reciprocal-checks), and exactly one `SwitchMLAG` with `Manage` per switch. Without a match neither switch gets the MLAG.
2. **Both switchlets check their own switch**, without writing anything, and report in `status.mlag` of their `SwitchConfig` (see [MLAG in the switchlet](switchlet.md#mlag)).
3. **The manager releases one switch after the other**: the first by name when both reports are eligible, no older than 5 minutes and of the current pair, both switchlets are connected and the switch has applied its other configuration. The second follows when the first has applied and confirmed the MLAG.

The `Compiled` condition of each `SwitchMLAG` shows where it stands:

| Reason | Meaning |
| --- | --- |
| `Compiled` (`True`) | Released to the switch. `Applied` shows whether the switch applied it |
| `MLAGPairMismatch` | The pair does not match. The message names each difference |
| `MLAGCheckPending` | A report is missing or old, a switchlet is not connected or must be upgraded, or the switch has other configuration to apply first |
| `MLAGNotEligible` | A switch reported that it cannot take the MLAG. The message has its reason |
| `MLAGWaitingForPeer` | Both are eligible; the other switch goes first |
| `MLAGReleaseRolledBack` | The switch rolled the release back. The message has what it reported |

A report counts as old by the manager's clock. Synchronize the clocks of the switches (NTP).

**What stays once MLAG is released.** Old reports, a disconnected switchlet, a manager restart or a pair that no longer matches do not take it back. A mismatch is reported, and the message says that the switch keeps the MLAG.

**Changing a released pair.** Edit both objects. While they do not match, both switches keep the released section. Once they match again, the pair is checked like a new one, and released in the same order. Until then both switches keep the MLAG configuration they have; nothing is removed. The switchlet only adds to MLAG configuration: you can add members, but a changed address, peer link or timer, or a removed member, is reported as `ConfigurationConflict`. Undo the change, or reprovision the switch.

**Deleting one side.** The switch of the deleted object keeps its MLAG configuration, because the switch never deletes it, and reports it as `DeleteBlocked` (see [Releasing kept configuration](switchcommand.md#releasing-kept-configuration)). The other switch keeps its MLAG too and reports the mismatch.

**After a rollback.** If a switch rolls the release back, its MLAG goes back to being checked only, so that it does not fail the switch's other changes. It is not released again on its own, and neither is a second switch that waits for it. Fix the cause, then delete the `SwitchMLAG` of that switch and create it again.

**Reprovisioning one switch.** After a new `spec.provisioningGeneration` the switch gets its MLAG in the same steps as a new one. The other switch keeps its MLAG meanwhile. In a staged rollout, the changes of its MLAG peer and of the spines wait until it enrolled again and applied its new `SwitchConfig`.

In a `Fabric` with a [staged rollout](staged-rollout.md), the check and the release are two changes, and each waits for its batch.

## EVPN/VXLAN

| Resource | Spec | Immutable target identity |
| --- | --- | --- |
| `SwitchMLAG` | Reciprocal pair and timers (above) | `MLAG\|domainID` |
| `SwitchVXLANTunnel` | `name`, IPv4 `sourceAddress`, `evpnNVO` | `VXLANTunnel\|name` |
| `SwitchVLANVNI` | `tunnel`, `vlanID` 1–4094, `vni` 1–16777215, `routeDistinguisher`, non-empty `importRouteTargets` and `exportRouteTargets` | `VLANVNI\|tunnel\|vlanID` |
| `SwitchEVPNPeer` | `vrf: default` only, IP `address`, nonzero uint32 `remoteASN`, same-family IP `localAddress`, `adminState` (default `Down`) | `EVPNPeer\|default\|canonicalAddress` |

All `switchRef` values are immutable.

### Route distinguishers and route targets

- RD and RT values accept `ASN:number` and `IPv4:number`, with native 16-bit and 32-bit component bounds.
- Route targets are sets; duplicates are rejected.
- On a single switch (including endpoint aliases), competing VLAN/VNI, RD or overlapping RT claims are rejected. Cross-VNI route leaking is not supported.
- Corresponding VNIs on different switches can use matching RTs.

### Order

The switchlet applies the underlay, the VLAN, the tunnel, the mappings and the
peers of one generation in the right order and enables new peers last; see
[EVPN/VXLAN](evpn-vxlan.md#deployment-order). A `SwitchEVPNPeer` needs a
`SwitchBGPPeer` with `managementPolicy: Manage` and the same address, remote ASN
and local address. See [BGP and DHCP relay](./bgp-relay.md).

Ownership between the two peer resources:

- `SwitchEVPNPeer` owns only the `l2vpn_evpn` address-family fields.
- `SwitchBGPPeer` keeps ownership of the neighbor's ASN, source address and admin fields.
- Incompatible shared-neighbor fields are rejected.

### Admin state

`SwitchEVPNPeer.adminState` controls the address family. `Up` needs the
advertisement (`SwitchEVPN`) and its policy; see [EVPN/VXLAN](evpn-vxlan.md).

Not included: ESI, EVPN multihoming, L3VNI and IRB.
