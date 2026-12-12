# Tenant intent: VPC, Subnet, VPCPeering, External

Device resources describe one switch at a time. The intent kinds describe a tenant network once, and the intent compiler turns them into device resources for every affected switch. The device resources then go through the `SwitchConfig` compiler, the write gates and, where configured, the [staged rollout](/usage/staged-rollout), exactly like device resources that a network engineer writes.

The intent compiler is off by default. It needs the manager flags `--enable-switchconfig-compiler` and `--enable-intent-compiler`.

| Intent kind | Produces, per switch | Status |
| --- | --- | --- |
| `VPC` | `SwitchVRF` on every selected switch | Compiled |
| `Subnet` | `SwitchVLAN` (members from `attachments`), `SwitchVLANVNI` (L2VNI), `SwitchL3Interface` (anycast gateway on `Vlan<id>` in the VPC's VRF) on every switch of the VPC | Compiled |
| `External` | `SwitchL3Interface` (routed port in the VPC's VRF), `SwitchBGP` (VRF instance advertising the VPC's Subnet prefixes), `SwitchBGPPeer` (eBGP to the external router) on the border switch | Compiled |
| `VPCPeering` | nothing | Validated only: route leaking between VRFs is not in `SwitchConfig` schema version 1, so it reports `Compiled=False`, reason `NotRepresentable` |

All intent kinds are cluster-scoped, so that the device resources they produce can carry an owner reference to them.

## Rules the intent compiler keeps

- **Always `Manage`.** Every produced object has `managementPolicy: Manage`. It still needs the same manager and agent write gates as any other `Manage` object; the intent compiler opens none.
- **Owned and cleaned up.** Every produced object is named `<kind>-<intent name>[-<switch>]-<hash>`, has a controller owner reference (with `blockOwnerDeletion`) to its intent object, and has the labels `sonic.k8c.io/intent=<kind>` and `sonic.k8c.io/intent-name=<name>`. Deleting the intent object lets the garbage collector delete them. A produced object that is no longer needed, for example because a switch no longer matches the VPC's `switchSelector`, is deleted at once.
- **Never adopts.** An object with the name the intent compiler would use, but without its owner reference, is never changed: the intent object reports `Compiled=False`, reason `ConflictingClaim`. The intent compiler also does not create an object whose switch target (VLAN ID, VRF name, interface, BGP instance, neighbor) a device resource outside the intent layer already claims on that switch, because the `SwitchConfig` compiler would then drop both claims. Such an object is left out and reported (if the intent compiler had already created it, because the other object appeared later, it deletes its own, so that the other object keeps its target); the other switches are not blocked.
- **Updates only its own fields.** On update it sets the spec, its two labels and its owner reference. Finalizers, annotations and status that other controllers keep on the object are left as they are.
- **Stable allocation.** VLAN IDs, VNIs and route targets of a `Subnet` and the VRF name of a `VPC` are allocated once and recorded in the intent object's status (`status.vlanID`, `status.vni`, `status.routeTarget`, `status.vrf`) before any device resource refers to them. They are never changed afterwards, so they survive manager restarts. Each is the lowest free value of its range that no other intent object records and that no device resource outside the intent layer uses on any switch. Allocation reads the API server, not the cache, and each intent kind has a single worker, so the same value is never handed out twice. If two intent objects record the same value anyway (for example after a status restore), the older one keeps it and the younger one reports `ConflictingClaim` and produces nothing.
- **A transient problem keeps the network running.** While the VPC has no VRF yet, or its selector or the Subnet's gateway is invalid, the existing device resources are left unchanged. A deleted VPC removes the device resources of its Subnets and Externals.

| Flag | Default | Meaning |
| --- | --- | --- |
| `--intent-vlan-range` | `1000-2999` | VLAN IDs allocated to Subnets |
| `--intent-vni-range` | `100000-199999` | VNIs allocated to Subnets |
| `--intent-route-target-asn` | `65000` | Two-octet ASN of the route targets, `<asn>:<vni>` |

Changing a range later does not move values already allocated.

## Conditions

Each intent object has two conditions that aggregate the conditions the `SwitchConfig` compiler writes on the produced device resources:

- `Compiled` is `True` when every produced object is `Compiled=True` for its current generation. It is `False` when the intent object itself cannot be compiled (reasons `DependencyMissing`, `ConflictingClaim`, `InvalidConfiguration`, `AllocationExhausted`, `NotRepresentable`, `NoSwitches`) or a produced object is `Compiled=False` (reason `DeviceObjectNotCompiled`, the message names the object and its reason). It is `Unknown` with reason `Pending` while the `SwitchConfig` compiler has not processed every produced object yet.
- `Applied` is `True` when every produced object is `Applied=True`, `False` when one is `Applied=False` (for example `RolledBack`), and `Unknown` while the switches have not applied the generation yet.

`status.deviceObjects` lists the produced objects and `status.switches` the switches the intent object is compiled for.

## The fabric underlay

The intent layer describes tenants, not the fabric. A platform team provides per leaf, once:

- a `SwitchVXLANTunnel` in `Manage` policy (one per switch: the Subnet's L2VNI uses it, and its source address is the route distinguisher's first part, `<source>:<vlan>`);
- the underlay `SwitchBGP` (default VRF) and `SwitchBGPPeer`s; an `External` takes the ASN and router ID of the border switch's default-VRF `SwitchBGP` for the VPC's BGP instance;
- a `SwitchEVPN` and the `SwitchEVPNPeer`s, with a `mappingSelector` that selects the produced `SwitchVLANVNI`s:

```yaml
apiVersion: sonic.k8c.io/v1alpha1
kind: SwitchEVPN
metadata:
  name: leaf1-evpn
spec:
  switchRef:
    name: leaf1
  managementPolicy: Manage
  tunnel: vtep
  adminState: Up
  mappingSelector:
    matchLabels:
      sonic.k8c.io/intent: Subnet
```

`mappingSelector` (on `SwitchEVPN` and on `Leaf` `SwitchEVPNPeer`s) adds the `Manage` `SwitchVLANVNI`s of the same switch that match it to `mappingRefs`. Unlike an explicit reference, a selected mapping that is not compiled is left out without excluding the EVPN object, so one tenant's broken Subnet cannot take down EVPN for the whole switch. A `SwitchEVPNPeer` carries at most 16 import and 16 export route targets in schema version 1: selected mappings are added in VLAN order while they fit, and a mapping that does not fit is left out of the generation (its `SwitchVLANVNI` reports `Compiled=False`, reason `NotRepresentable`) instead of the peer. An empty selector is refused, because it would select every mapping.

Only the `SwitchConfig` compiler resolves `mappingSelector`. EVPN and EVPN peers are still written by their per-kind reconcilers, which refuse an object that sets it and write nothing for it (reason `DependencyNotReady`). The per-kind check that lets a shared underlay `SwitchBGPPeer` go `Up` only with an explicit EVPN policy also still counts only `mappingRefs`, so with `--deliver-switchconfig` such a neighbor is refused until its EVPN peer has explicit references. Until EVPN moves to `SwitchConfig` delivery or the switchlet, a selector therefore takes effect only on switches that apply their `SwitchConfig` themselves.

## Example: two tenants

```yaml
apiVersion: sonic.k8c.io/v1alpha1
kind: VPC
metadata:
  name: tenant-a
spec:
  switchSelector:
    matchLabels:
      role: leaf
---
apiVersion: sonic.k8c.io/v1alpha1
kind: Subnet
metadata:
  name: a-web
spec:
  vpc: tenant-a
  prefix: 10.10.1.0/24        # gateway defaults to 10.10.1.1
  attachments:
  - switch: leaf1
    interfaceName: Ethernet0
  - switch: leaf2
    interfaceName: Ethernet0
    tagged: true
---
apiVersion: sonic.k8c.io/v1alpha1
kind: External
metadata:
  name: a-internet
spec:
  vpc: tenant-a
  switch: leaf1
  interfaceName: Ethernet48
  address: 192.0.2.1/31
  peer:
    address: 192.0.2.0
    asn: 64999
  importPrefixes:
  - 0.0.0.0/0
```

A second tenant is a second `VPC` with its own `Subnet`s; it gets its own VRF, VLANs, VNIs and route targets.

## Limits of schema version 1

- **Asymmetric IRB only.** `SwitchConfig` schema version 1 has no L3VNI, so every Subnet of a VPC is configured on every switch of the VPC and traffic between Subnets is routed on the ingress leaf.
- **No anycast gateway MAC.** The gateway address is the same on every switch, but schema version 1 cannot set a shared gateway MAC (SAG); hosts see a different gateway MAC per leaf.
- **No route leaking.** `VPCPeering` is validated but produces nothing; an `External` serves exactly one VPC.
- **VLANs are still written by the per-kind VLAN reconciler** with reconcile policy `Additive` and deletion policy `Orphan`: deleting a Subnet does not remove its VLAN from the switch on that write path.
