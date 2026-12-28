# LAG and L3 Consumer Mappings

This page describes how port channel (LAG) and static route resources map to
SONiC CONFIG_DB tables and the daemons that consume them. The mappings were
verified against SONiC `202511.1217682-4784cca11`.

## LACP

Only **active LACP** is supported. SONiC's `teammgrd` always builds the teamd
runner with `active: true`, and there is no CONFIG_DB field for passive mode.
Passive requests are rejected rather than written as inert data.

| Table | Fields |
| --- | --- |
| `PORTCHANNEL` | `admin_status`, `mtu`, `min_links`, `fast_rate` |
| `PORTCHANNEL_MEMBER` | Physical membership |

`min_links` and `fast_rate` are only applied when the LAG is created. Changing
them on an existing LAG is rejected.

## Static routes

Both consumers read `STATIC_ROUTE|<vrf>|<canonical-prefix>` with
comma-separated, positionally aligned `nexthop`, optional `ifname` and
`distance` fields.

| Consumer | Selected when | `advertise` field | Runtime tag |
| --- | --- | --- | --- |
| Traditional `bgpcfgd` | `frr_mgmt_framework_config` absent or `false` | Written as `advertise=false` | 2 |
| Unified `frrcfgd` | `frr_mgmt_framework_config=true` | Omitted (not consumed) | 0 |

### Unified (`frrcfgd`) behavior

- The `STATIC_ROUTE` event handler enters the route's VRF and does not require a
  BGP ASN.
- The startup template (`/usr/local/sonic/frrcfgd/staticd.db.conf.j2`) checks
  that **every** field has the same number of entries. A scalar
  `advertise=false` on a multi-next-hop route would break startup rendering.
  The operator therefore omits `advertise` and rejects routes that already
  contain unsupported fields such as `advertise`, instead of removing them.
- The dynamic handler and the startup template produce identical commands for
  IPv4 ECMP and IPv6 VRF routes, with tag 0.
- Existing redistribution configuration in the target VRF is rejected. The
  operator does not create redistribution and does not rely on `advertise` to
  suppress it. BGP `network` statements are managed separately.

Runtime verification reads FRR JSON and checks the consumer-specific tag,
static protocol, distance and active next hops.

Changing the `frr_mgmt_framework_config` flag alone is not a supported way to
switch consumers on a running switch. The mode is part of the [base
configuration](provisioning.md#base-configuration) that a switch is installed with.

## Coexistence with other configuration

The port dependency checker understands the `PREFIX_SET`, `PREFIX`,
`DHCPV4_RELAY` and `DHCP_RELAY` schemas. It validates prefix identity,
sequence, family and mask ranges, relay VLAN identity, server families and
known option fields. Unknown fields and opaque selectors are rejected. A
relay's `source_interface` that references a physical port or LAG counts as a
dependency.

### ACL, QoS and buffer settings

ACL, QoS and buffer rows of other ports do not block a routed Ethernet or port channel
interface or a `SwitchPortChannel`. The switchlet accepts these rows and never
changes them on behalf of the interface:

- `BUFFER_POOL` and `BUFFER_PROFILE` rows with the fields that
  [`SwitchBufferPool` and `SwitchBufferProfile`](./buffers.md) write;
- `BUFFER_PG` rows (PG 0–7) and `BUFFER_QUEUE` rows (queue 0–15, not on VOQ
  switches) of existing Ethernet ports. The key may list several ports, for
  example `Ethernet4,Ethernet8|3`;
- `BUFFER_PORT_INGRESS_PROFILE_LIST` and `BUFFER_PORT_EGRESS_PROFILE_LIST`
  rows of existing Ethernet ports, with existing profiles of that direction;
- `DSCP_TO_TC_MAP`, `DOT1P_TO_TC_MAP`, `TC_TO_QUEUE_MAP`,
  `TC_TO_PRIORITY_GROUP_MAP` and `SCHEDULER` rows;
- `PORT_QOS_MAP` rows of existing Ethernet ports with only the fields
  `dscp_to_tc_map`, `dot1p_to_tc_map`, `tc_to_queue_map` and `tc_to_pg_map`,
  and `QUEUE` rows with only `scheduler`. What they refer to must exist;
- `ACL_TABLE` rows that are bound to nothing, to control plane services or to
  existing Ethernet and port channel interfaces, and their `ACL_RULE` rows with
  the actions `FORWARD`, `DROP` and `ACCEPT`.

The switchlet refuses to observe or manage the interface when:

- one of these rows names the interface itself or a member of its port channel,
  also inside a list, or in a buffer row inside a range such as
  `Ethernet0-11|7`. The message names the row:
  `interface Ethernet0 dependency in BUFFER_PG|Ethernet0|7`;
- one of these rows is malformed, has unknown fields or refers to something that
  does not exist. The message names the row. This includes selectors the switchlet
  cannot resolve to ports (aliases, `PORT_QOS_MAP|global`), rules that redirect
  or mirror, `pfc_enable` and `wred_profile`;
- CONFIG_DB has rows in a table that the checker does not support, such as
  `WRED_PROFILE`, `MIRROR_SESSION` or `ACL_TABLE_TYPE`. The message starts with
  `unsupported table <table> elsewhere in CONFIG_DB`: the problem is that table,
  not the interface.

A refusal changes nothing on the switch.

So a routed interface cannot have an ACL, QoS or buffer binding of its own. An
ACL bound to a port channel does not affect its members or its VLANs, but the
port channel then cannot have an address. Do not declare both: the binding can
still be accepted when it is written after the address, and every later
generation that checks the interface is then refused.

### VXLAN, EVPN and MLAG settings

VXLAN tunnels, L2VNI mappings, EVPN policies and an MLAG domain do not block a
routed interface or a `SwitchPortChannel` that they do not name. The switchlet
accepts the rows that `SwitchVXLANTunnel`, `SwitchVLANVNI`, `SwitchEVPN`,
`SwitchEVPNPeer` and `SwitchMLAG` write (`VXLAN_TUNNEL`, `VXLAN_EVPN_NVO`,
`VXLAN_TUNNEL_MAP`, `BGP_GLOBALS_EVPN_VNI`, `BGP_GLOBALS_EVPN_VNI_RT`,
`ROUTE_MAP`, `EXTENDED_COMMUNITY_SET`, `MCLAG_DOMAIN`, `MCLAG_INTERFACE`).

It still refuses when a row names the interface, such as an MLAG peer link or
member (`interface PortChannel1 dependency in MCLAG_DOMAIN|1`), and when a row
has other fields or, for `ROUTE_MAP` and `EXTENDED_COMMUNITY_SET`, was not
written for an EVPN peer. The message names the row.

### Supported mode combinations

| Routing feature | `frr_mgmt_framework_config` | Routing config mode |
| --- | --- | --- |
| Static routes and BGP (unified) | `true` | absent, `separated` or `unified` |
| Static routes (traditional) | absent or `false` | absent or `separated` |

The BGP planner requires the unified framework (see [Network Resources](./network-resources.md#bgp-backend)).

### Test coverage

- Planner tests cover BGP, peers, DHCP relay, LAG, physical and LAG L3
  interfaces and dual-stack static routes applied in both dependency-respecting
  orders, followed by re-planning the full configuration.
- Full fixtures cover dual-stack relay in the default VRF and native IPv4 relay
  in a named VRF, each combined with BGP, LAG/L3 and dual-stack static routes.
- Tests against a disposable Redis exercise field merging, journaling and
  preservation of unmanaged data.
- Service activation and hardware runtime are mocked. These tests do not cover
  live deployment or forwarding.

## Limitations

- Passive LACP is not supported.
- `min_links` and `fast_rate` cannot be changed after LAG creation.
- IPv6 DHCP relay in a named VRF is not supported, so a named-VRF IPv6 relay
  declaration is not a supported configuration.
