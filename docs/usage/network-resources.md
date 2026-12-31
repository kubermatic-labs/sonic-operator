# Network Resources

The operator provides cluster-scoped resources that describe additive network
configuration on a SONiC switch: port channels, VRFs, L3 interfaces, static
routes, BGP, BGP peers and DHCP relay.

Every resource requires `spec.switchRef.name` and defaults to
`spec.managementPolicy: Observe`. Applying a resource in `Observe` mode does not
configure the switch. The resources express desired intent; whether a given
SONiC image supports a field is still subject to backend capability checks and
runtime verification.

Related APIs are documented in [traffic policy](traffic-policy.md) and
[MLAG / EVPN / VXLAN redundancy](redundancy.md). Each has its own group in the write ceiling.

## Resource kinds

| Kubernetes kind | Switchlet kind | Duplicate claim key within a switch |
| --- | --- | --- |
| `SwitchPortChannel` | `PortChannel` | `name` |
| `SwitchVRF` | `VRF` | `name` |
| `SwitchL3Interface` | `L3Interface` | `name`, regardless of VRF |
| `SwitchStaticRoute` | `StaticRoute` | `vrf` + canonical `prefix` |
| `SwitchBGP` | `BGP` | `vrf` |
| `SwitchBGPPeer` | `BGPPeer` | `vrf` + normalized `address` |
| `SwitchDHCPRelay` | `DHCPRelay` | `vlanID`, regardless of VRF |

When two resources claim the same target, the older one wins and the other one is
`Compiled=False` with reason `ConflictingClaim`.

## Enabling writes

A resource is written when

1. it sets `managementPolicy: Manage`,
2. it is valid, and no older resource claims the same target, and
3. the switchlet has the group of its kind in its
   [write ceiling](switchlet-reference.md#local-write-ceiling): `network` for the kinds on this
   page. The ceiling is set when the switch is installed.

The manager compiles it into the `SwitchConfig` of the switch, and the
[switchlet](switchlet.md) applies the generation as one transaction: verified,
confirmed over a new connection to kube-apiserver, saved, or rolled back.

## Deletion

Deleting a resource drops it from the `SwitchConfig`. The switch then removes the
configuration that it added for the resource, and leaves what was there before or
what it cannot remove safely; `kubectl sonic diff` and the `Configured` condition
name what stays. See [Ownership and deletes](switchlet-reference.md#ownership-and-deletes).

## Fields and defaults

| Resource | Fields and defaults |
| --- | --- |
| Port channel | `name: PortChannel0..9999`; unique `members: [EthernetN]`; `minLinks: 1`; `lacpMode: active` (only supported mode); `fastRate: false`; `mtu: 9100`; `adminState: Up` |
| VRF | `name: VrfNAME` (maximum 15 characters); no VNI; does not create the management or default VRF |
| L3 interface | `name: EthernetN`, `PortChannelN`, `VlanN` or `LoopbackN`; `vrf: default`; unique dual-stack `addresses` in CIDR notation, retaining host bits |
| Static route | `vrf: default`; canonical network `prefix`; `nextHops` with IP `address`, optional `interfaceName`, and `distance: 1`; next-hop family must match the prefix |
| BGP | `vrf: default`; `mode: Unified`; nonzero `localASN`; IPv4 `routerID`; `prefixes: []` (no implicit redistribution or advertisements) |
| BGP peer | `vrf: default`; IP `address`; nonzero `remoteASN`; optional same-family `localAddress`; `addressFamilies: [ipv4Unicast, ipv6Unicast]` (at least one); `adminState: Down`; `maxPrefixes: 1000` |
| DHCP relay | `vlanID: 1..4094`; `vrf: default`; independent `ipv4Servers` and `ipv6Servers`; at least one server is required in both Observe and Manage |

Validation rules:

- Switch references, target identifiers and VRF bindings are immutable.
- Names must be canonical native names, not aliases.
- L3 addresses keep host bits (`192.0.2.1/24`); route and BGP prefixes must be
  canonical networks (`192.0.2.0/24`).
- CRD CEL validation enforces IP families, canonical prefixes and immutable
  fields. Lists and strings are bounded. The controller and backend validate
  requests again before writing.
- ASN and maximum-prefix fields are unsigned 32-bit values, exposed with
  OpenAPI `int64` format and the range 1..4294967295.

### Sample

[`config/samples/network-features.yaml`](https://github.com/kubermatic-labs/sonic-operator/blob/main/config/samples/network-features.yaml)
contains the seven network resources. It assumes a Switch named `leaf` and an
existing VLAN 10.

- The dual-stack SVI, IPv4/IPv6 static routes, BGP instance, peer and relay all
  use `vrf: default`.
- `VrfBlue` is an independent named-VRF example; no other sample resource binds
  to it.
- All resources stay in `Observe`, the peer stays `Down`, and `prefixes: []`
  requests no BGP origination.

## BGP and DHCP relay activation

### BGP backend

BGP needs `frrcfgd` (`frrMode: Unified` in the [base
configuration](provisioning.md#base-configuration) of the switch), with
`DEVICE_METADATA|localhost.frr_mgmt_framework_config=true`. Traditional
`bgpcfgd` is not supported. `spec.mode: Traditional` of a `SwitchBGP` is accepted
by the API, but the switchlet does not know it: it applies every `SwitchBGP` as
`Unified`, which fails and is rolled back on a switch in the other mode.

Nothing changes the FRR mode of a running switch. Setting the metadata flag by
hand is not a migration; install the switch again to change it.

### Peer activation

A peer can be created with `adminState: Up`. The switchlet first writes it shut
down with its complete policy, verifies that in the running FRR configuration, and
enables it last, in the same generation. See
[BGP and DHCP Relay](./bgp-relay.md) for details.

### DHCP relay

- IPv6 relay is supported only in the default VRF.
- Named-VRF relay is supported only by the native DHCPv4 consumer. Legacy IPv4
  and IPv6 named-VRF requests are rejected.
- The SVI must be in the requested VRF and have an address for each relay
  family.
- At least one server is required, even in `Observe`.
- Legacy IPv4 and IPv6 relay management activates changes through a journaled
  restart of the shared `dhcp_relay.service`, followed by startup and runtime
  checks. **This restart interrupts all relay instances in the container,
  including unmanaged VLANs.**
- Native IPv4 uses its dynamic consumer. Applied-configuration readback is not
  available for native IPv4-only relay, so its runtime state is reported as
  unverified.

## Status

The conditions follow from what the switchlet reports for the generation that
includes the resource; see [Status of the network and host
objects](switchlet.md#status-of-the-network-and-host-objects).

- No condition proves packet forwarding, DHCP leases, BGP sessions or end-to-end
  reachability.
- `RuntimeReady` is not reported per resource.

## Limitations

- Unknown and unmanaged configuration is preserved.
- LAG members must exist, have compatible speed and MTU, and not belong to
  another LAG, VLAN or routed interface. Declare dependencies explicitly.
- L3 bindings require the VLAN or port channel and the VRF to exist. DHCP relay
  requires an SVI address for each enabled family in the matching VRF.
- The management interface `eth0` cannot be used.
- Ordinary network writes never replace the whole `frr.conf`. No whole-switch reload is requested.
- LACP supports active mode only; passive requests are rejected.
- Default-mode BGP requires the unified consumer. IPv6 relay requires the
  default VRF. A field existing in the CRD does not mean every SONiC image
  supports it.
- Test with a controlled
  peer before advertising prefixes, and verify DHCP forwarding with real
  clients for IPv4 and IPv6 separately.
- Controller and schema tests do not cover hardware forwarding, peer sessions,
  route advertisement or DHCP client behavior.

## Port fields and loopbacks

### Port speed, MTU and FEC

`SwitchInterface.spec.managementPolicy` controls the optional `speed`, `mtu`
and `fec` fields, and the [admin state](#port-admin-state). It defaults to
`Observe`, which writes nothing to the port. Results are reported in
`status.portConfiguration`, independent of inventory and carrier state.

```yaml
apiVersion: sonic.k8c.io/v1alpha1
kind: SwitchInterface
metadata:
  name: existing-interface-resource
spec:
  switchRef:
    name: mgmt-01
  handle: existing-handle
  nativeName: Ethernet0
  managementPolicy: Observe
  speed: 1000
  mtu: 9100
```

- Use the existing resource name, handle and UID. Declare only values you have
  freshly verified on the device.
- Omitted MTU/FEC fields stay unowned; do not fill in defaults.
- Supported values: speed 1000, 10000, 25000 or 100000 Mbit/s; MTU 1280..9216;
  FEC `none`, `rs` or `fc`, only when already present on the port.
- `Manage` adopts equal values and repairs drift back to them. Changing an
  adopted value requires separate platform qualification and is rejected.
- Lane or layout changes block repair.
- Autonegotiated speed/FEC and MACsec MTU are out of scope.

Verification:

- Runtime compares APPL_DB with SAI port speed, MTU and FEC. A down carrier
  does not prevent configuration or persistence readiness.
- Persistence requires both the durable owner journal and a readback of
  `/etc/sonic/config_db.json`.
- Saved lanes, index, subport, autoneg and MACsec context must match the live
  context recorded in the journal. These are unowned context, not writable
  fields. A save that keeps a different layout stays pending until the saved
  configuration matches the adopted live layout.

### Port admin state

The operator sets `spec.adminState` (`Up` or `Down`) on the port only if the
`SwitchInterface` has both `managementPolicy: Manage` and the annotation
`sonic.k8c.io/manage-admin-state: "true"`. Unlike speed, MTU and FEC, the admin state
is set, not adopted: a wrong `Down` shuts the port down. Check `spec.adminState`
before you set the second of the two.

| `managementPolicy` | Annotation `"true"` | Admin state of the port |
| --- | --- | --- |
| `Manage` | yes | Set to `spec.adminState` |
| `Manage` | no | Left as it is |
| `Observe` (default) | yes or no | Left as it is |

With `Observe`, the annotation has no effect. `status.adminStateManaged` is then not
set, and the condition `AdminPersistenceReady` is `False` with reason `WritesDisabled`
and says so.

- **From `Manage` to `Observe`**, or when the annotation is removed: the operator
  releases the admin state with the next `SwitchConfig` generation. The port keeps the
  admin state it has at that moment. It is not set back to an earlier value.
- **From `Observe` to `Manage`** with the annotation: the operator sets
  `spec.adminState` again, also if somebody changed the port in the meantime.

::: warning Changed behavior on upgrade
Earlier versions set the admin state with the annotation alone, also with `Observe`.
When you upgrade the manager, it releases the admin state of every `SwitchInterface`
that has the annotation without `managementPolicy: Manage`. The ports stay up or down
as they are, but later changes of `spec.adminState` have no effect. As with every
generation, the switchlet saves the whole running configuration once it is confirmed,
with what somebody changed on the switch and did not save. List these objects before
the upgrade:

```sh
kubectl get switchinterfaces -o json | jq -r '.items[]
  | select(.metadata.annotations["sonic.k8c.io/manage-admin-state"] == "true")
  | select(.spec.managementPolicy != "Manage")
  | "\(.metadata.name) \(.spec.nativeName) \(.spec.adminState)"'
```

To keep the admin state managed, set `managementPolicy: Manage`. This also adopts
`speed`, `mtu` and `fec` if the object declares them: they must equal what the switch
has, or the generation is rolled back. Remove the ones that the operator should not
own. For the other objects, remove the annotation.
:::

### Loopbacks

`SwitchL3Interface` accepts canonical `Loopback0` through `Loopback4095`:

```yaml
apiVersion: sonic.k8c.io/v1alpha1
kind: SwitchL3Interface
metadata:
  name: mgmt-01-loopback0
spec:
  switchRef:
    name: mgmt-01
  managementPolicy: Observe
  name: Loopback0
  addresses:
    - 10.1.0.1/32
```

Loopbacks use native `LOOPBACK_INTERFACE` entries. Runtime verification
requires matching APPL_DB address rows and non-tentative kernel addresses on
the dummy interface, with the expected VRF binding. Saved-state readback is checked independently.

### Downgrading the switchlet

Port records, `port_layout` and `LOOPBACK_INTERFACE` records are stored in the
network journal of the switch. A switchlet that predates these record types cannot
load the journal. Do not delete journals or drop records to make an older switchlet
run.

A switchlet that still sets `send_community` on EVPN peers refuses a switch with an
EVPN peer that is `Up` and lacks this field, for example with
`disable EVPN AF before policy changes`.

## CONFIG_DB ownership reference

| CONFIG_DB scope | Owner |
|---|---|
| Typed network, VLAN and port fields | The network resources on this page and `SwitchInterface`. Omitted fields stay unowned. |
| Management addresses, routes and explicit MAC | `SwitchManagement`. An omitted MAC is retained with `macOwned: false`; the observed MAC is reported separately. |
| Supported NTP and SNMP fields, syslog servers, DNS servers and the time zone | `SwitchSystem`. Credentials are not included in published artifacts. |
| `AUTO_TECHSUPPORT`, `BANNER_MESSAGE`, `CRM`, `FEATURE`, `FLEX_COUNTER_TABLE`, `KDUMP`, `LOGGER` | Not covered. Not owned and not verified against image defaults. |
| Password hardening, `SYSLOG_CONFIG`, `SYSTEM_DEFAULTS`, `VERSIONS` | Not covered. Not owned and not verified against image defaults. |

The presence of a table does not indicate whether its values are image
defaults.
