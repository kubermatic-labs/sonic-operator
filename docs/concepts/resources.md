# Resources

sonic-operator defines the custom resources below in the API group
`sonic.k8c.io/v1alpha1`. All of them are
**cluster-scoped** except `SwitchConfig`, `SwitchCommand`, `SwitchArtifact` and
`SwitchArtifactRollout`, which live in the namespace `sonic-switches`.

For the full schema of every resource, see the [API Reference](/api-reference/api).

## At a glance

| Purpose | Kinds |
| --- | --- |
| Switches and ports | `Switch`, `SwitchInterface` |
| Network | `SwitchVLAN`, `SwitchPortChannel`, `SwitchVRF`, `SwitchL3Interface`, `SwitchStaticRoute`, `SwitchBGP`, `SwitchBGPPeer`, `SwitchDHCPRelay` |
| Overlay and redundancy | `SwitchVXLANTunnel`, `SwitchVLANVNI`, `SwitchEVPN`, `SwitchEVPNPeer`, `SwitchMLAG` |
| Traffic policy | `SwitchACLPolicy`, `SwitchACLBinding`, `SwitchQoSMap`, `SwitchQoSBinding`, `SwitchScheduler`, `SwitchBufferPool`, `SwitchBufferProfile`, `SwitchBufferPG`, `SwitchBufferQueue` |
| Host settings | `SwitchSystem`, `SwitchManagement` |
| Fabric and tenants | `Fabric`, `VPC`, `Subnet`, `VPCPeering`, `External` |
| Operations | `SwitchCommand`, `SwitchArtifact`, `SwitchArtifactRollout` |
| Written by the manager | `SwitchConfig` |

## Core resources

### Switch

Represents a physical switch and its management connectivity.

Spec fields:

- `management.host`: switch management host or IP address, for you; the manager does not connect to it.
- `macAddress` and `serialNumber`: the hardware identity of the switch. Its join token is bound to both.
- `provisioningGeneration`: a positive value lets the switch [enroll](/usage/provisioning#enrollment); a higher one gives it a new identity.
- `baseConfiguration`: the FRR mode and port breakouts, set [when the switch is installed](/usage/provisioning#base-configuration).
- `paused`: holds back every new write to the switch. See [Pausing a switch](/usage/switch-pause).
- `ports[]`: declared list of physical port names.
- `ztp`: the source address that identifies the switch when it requests its ZTP script
  (see [Provisioning](/usage/provisioning)).

Status fields:

- `state`: `Pending`, `Ready`, or `Failed`.
- `macAddress`: observed switch MAC address.
- `firmwareVersion`: observed SONiC OS version.
- `sku`: observed hardware SKU.
- `ports[]`: observed ports and interface references.
- `switchConfigGeneration` and `appliedSwitchConfigGeneration`: the generation of the `SwitchConfig`, and the last one the switch applied.
- `conditions`: among others `SwitchletConnected`, `DeviceReported` and `Compiled`. See [The switchlet](/usage/switchlet).

### SwitchInterface

Represents a single interface and its admin and operational state. The
controller creates these from discovered interfaces.

Spec fields:

- `handle`: interface handle on the device, for example `Ethernet0`.
- `switchRef`: reference to the owning `Switch`.
- `adminState`: desired admin state (`Up`, `Down`, `Unknown`).

Status fields:

- `adminState`: observed admin state.
- `operationalState`: observed operational state.
- `neighbor`: neighbor details, when available.
- `state` and the condition `Observed`: whether these values are current. See
  [Device facts](/usage/switchlet#device-facts).

## Feature resources

| Resource | Purpose | Documentation |
| --- | --- | --- |
| `SwitchVLAN` | Layer-2 VLAN and its members on one switch | [Layer-2 VLANs](/usage/vlans) |
| `SwitchSystem` | NTP, SNMP, syslog, DNS and the time zone | [Host resources](/usage/host-resources) |
| `SwitchManagement` | Management-plane settings | [Host resources](/usage/host-resources) |
| `SwitchVRF` | VRF | [Network resources](/usage/network-resources) |
| `SwitchPortChannel` | Port channel (LAG) | [Network resources](/usage/network-resources), [LAG and Layer 3](/usage/lag-l3-mappings) |
| `SwitchL3Interface` | Layer-3 interface addressing | [Network resources](/usage/network-resources), [LAG and Layer 3](/usage/lag-l3-mappings) |
| `SwitchStaticRoute` | Static route | [Network resources](/usage/network-resources) |
| `SwitchBGP` | BGP instance | [BGP and DHCP relay](/usage/bgp-relay) |
| `SwitchBGPPeer` | BGP neighbor | [BGP and DHCP relay](/usage/bgp-relay) |
| `SwitchDHCPRelay` | DHCP relay | [BGP and DHCP relay](/usage/bgp-relay) |
| `SwitchACLPolicy` | ACL policy | [ACL and QoS](/usage/traffic-policy) |
| `SwitchACLBinding` | Binding of an ACL policy to interfaces | [ACL and QoS](/usage/traffic-policy) |
| `SwitchQoSMap` | QoS map | [ACL and QoS](/usage/traffic-policy) |
| `SwitchQoSBinding` | Binding of QoS settings to interfaces | [ACL and QoS](/usage/traffic-policy) |
| `SwitchScheduler` | QoS scheduler | [ACL and QoS](/usage/traffic-policy) |
| `SwitchBufferPool` | Buffer pool | [Buffers](/usage/buffers) |
| `SwitchBufferProfile` | Buffer profile | [Buffers](/usage/buffers) |
| `SwitchBufferPG` | Priority-group buffer binding | [Buffers](/usage/buffers) |
| `SwitchBufferQueue` | Queue buffer binding | [Buffers](/usage/buffers) |
| `SwitchMLAG` | MLAG pairing | [Redundancy](/usage/redundancy), [MLAG](/usage/mlag) |
| `SwitchEVPN` | EVPN instance | [EVPN/VXLAN](/usage/evpn-vxlan) |
| `SwitchEVPNPeer` | EVPN peer | [EVPN/VXLAN](/usage/evpn-vxlan) |
| `SwitchVXLANTunnel` | VXLAN tunnel endpoint | [EVPN/VXLAN](/usage/evpn-vxlan) |
| `SwitchVLANVNI` | VLAN-to-VNI mapping | [EVPN/VXLAN](/usage/evpn-vxlan) |

## Operations

| Resource | Purpose | Documentation |
| --- | --- | --- |
| `SwitchCommand` | One command for one switch, and its result. Written by `kubectl sonic` | [Operator commands](/usage/switchcommand) |
| `SwitchArtifact` | The switchlet version that one switch runs, and optionally its rollback watchdog | [Switchlet upgrade](/site-artifacts#switchlet-upgrade) |
| `SwitchArtifactRollout` | The switchlet version of many switches, released in batches | [Fleet rollout](/site-artifacts#fleet-rollout) |

## Compiled resources

### SwitchConfig

With `--enable-switchconfig-compiler`, the manager compiles the feature resources of each `Switch` into one `SwitchConfig` in the `sonic-switches` namespace, named `<switch>-g<provisioningGeneration>` (see [Names of the switch's objects](/usage/provisioning#names-of-the-switchs-objects)). The [switchlet](/usage/switchlet) of the switch watches it and applies it. Nothing else configures a switch.

The compiler is off by default; the profile `config/install/switchlet` turns it on. It needs `config/switchconfig` (`kubectl apply -k config/switchconfig`), which creates the `sonic-switches` namespace and a Role there that lets the manager write `SwitchConfig`s and per-switch Secrets; the manager gets no cluster-wide write access to Secrets. When enabled, the compiler adds `Compiled` and `Applied` conditions to every source object and a `Compiled` condition to each `Switch`.

- Objects with `managementPolicy: Manage` are compiled into `spec`. `Observe` objects are listed in `spec.ownership.observed`. A `SwitchInterface` owns only the PORT fields it manages (the admin state only with `Manage` and the annotation `sonic.k8c.io/manage-admin-state: "true"`), listed in `spec.ownership.shared`.
- Each object is validated. An invalid or conflicting object is left out and marked `Compiled=False` with a reason; it does not block other objects. When two objects claim the same target, the older one wins.
- Every source object gets a `Compiled` and an `Applied` condition. `Applied` is `True` once `status.appliedGeneration` of the `SwitchConfig` reaches its `metadata.generation`.
- The output is deterministic: unchanged input never produces a new generation.
- Referenced Secret values (SNMP community and user passphrases) are copied into the Secret of the same name. The `SwitchConfig` refers to keys in it and never contains a value. Referenced Secrets are polled every 30 seconds, not watched, so a rotated value arrives within that interval. It also raises `spec.secretRevision`, a count, so that a new generation applies it (see [Changed Secret values](/usage/switchlet#changed-secret-values)). A pre-existing Secret of that name that is not controlled by the `Switch` is never taken over; the switch is marked `Compiled=False` with reason `SecretConflict`.
- When a referenced Secret cannot be read for another reason than that it does not exist, the previous `SwitchConfig` is kept and the `Switch` is marked `Compiled=False` with reason `SecretReadFailed` (see [When a Secret cannot be read](/usage/host-resources#when-a-secret-cannot-be-read)).
- The routing mode (`system.frrMode`) comes from `spec.baseConfiguration.frrMode` of the `Switch` and is checked, not changed.
- Above the 512 KiB budget, or when the switch reports schema versions and the compiler supports none of them, the previous `SwitchConfig` is kept and the `Switch` is marked `Compiled=False`.
- The metric `sonic_switchconfig_compiled_size_bytes{switch}` reports the compiled size per switch.

The switchlet reports `status.attemptedGeneration`, `status.appliedGeneration` and the `Configured`, `Running` and `Persisted` conditions. The manager mirrors the generations to `Switch.status.switchConfigGeneration` and `Switch.status.appliedSwitchConfigGeneration`, shown by `kubectl get switches`, and the result to the source objects.

### Fabric

A `Fabric` groups switches (label `sonic.k8c.io/fabric=<fabric>`) for fabric-wide operations. With `--switchconfig-staged-rollout` (off by default, requires `--enable-switchconfig-compiler`), `spec.rollout` releases new `SwitchConfig` revisions to the fabric's switches in batches. See [Staged rollout](/usage/staged-rollout).

### VPC, Subnet, VPCPeering, External

Tenant intent. With `--enable-intent-compiler` (off by default, requires `--enable-switchconfig-compiler`), a `VPC` becomes a `SwitchVRF` on each selected switch, a `Subnet` a `SwitchVLAN` and `SwitchVLANVNI` on each switch of its VPC (no gateway yet: the switchlet does not support IRB), and an `External` a routed port, a VRF `SwitchBGP` and an eBGP `SwitchBGPPeer` on its border switch. Produced objects are in `Manage` policy and owned by the intent object; `Compiled` and `Applied` on the intent object aggregate theirs. `VPCPeering` is validated only. See [Tenant intent](/usage/intent).
