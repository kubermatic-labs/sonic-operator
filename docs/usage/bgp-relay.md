# BGP and DHCP Relay

Use `SwitchBGP`, `SwitchBGPPeer` and the DHCP relay resources to manage a minimal, explicit BGP configuration and DHCPv4/DHCPv6 relay on SONiC switches. The operator writes native CONFIG_DB entries and relies on the shared network writer for ownership, snapshot compare-and-swap (CAS), persistence and the activation journal.

- **Observe** writes no setting. Every confirmed `SwitchConfig` generation, also one with observed objects only, saves the whole running configuration of the switch, unsaved changes by hand included.
- **Manage** needs `network` in the [write ceiling](switchlet-reference.md#local-write-ceiling) of the switchlet.

::: warning DHCP relay restarts
Managing legacy IPv4 or IPv6 relay restarts the shared `dhcp_relay.service`. This interrupts **all** relay instances in that container, including VLANs the operator does not manage. There is no separate per-resource restart flag.
:::

The ordinary BGP and relay backend never restarts SONiC, replaces `frr.conf`, changes the FRR management mode, or accepts arbitrary command text.

## Capabilities and mapping

| Feature | Native mapping and behavior |
| --- | --- |
| Unified BGP IPv4/IPv6 | `BGP_GLOBALS|<vrf>`: `local_asn`, `router_id`, `default_ipv4_unicast=false`, `default_shutdown=true`. Requires an existing `DEVICE_METADATA.frr_mgmt_framework_config=true`. |
| Explicit prefixes | `BGP_GLOBALS_AF_NETWORK|<vrf>|ipv4_unicast\|ipv6_unicast|<prefix>`, `backdoor=false`. Canonical networks only, no redistribution. An empty list originates nothing. FRR only originates a network if a matching route exists. |
| Export filters | `PREFIX_SET.mode=IPv4\|IPv6` and `PREFIX.action=permit\|deny`. Exact permits for the requested prefixes, followed by deny-all at sequence 4294967295. Names are `SONIC_OPERATOR_<VRF hash>_<AF>`. |
| Peers | `BGP_NEIGHBOR|<vrf>|<IP>`: `asn`, optional `local_addr`, `admin_status`. IPv4 or IPv6 transport. Default admin state is Down. |
| Peer BFD | `BGP_NEIGHBOR|<vrf>|<IP>`: `bfd=true\|false`, only if the peer has `bfd`. On or off, with the default timers (300 ms, 3 packets). With `bfd=true` also `keepalive` and `holdtime`, if the peer has neither. See [BFD](#bfd). |
| Peer password | Not supported: SONiC does not pass it on to FRR. See [BGP passwords](switchlet.md#bgp-passwords). |
| Peer address families | `BGP_NEIGHBOR_AF|<vrf>|<IP>|ipv4_unicast\|ipv6_unicast`: `admin_status=up`, `prefix_list_out`, `send_default_route=false`. One or both unicast AFs, independent of the transport family. |
| Prefix limit | Per-AF `max_prefix_limit`, default 1000 and nonzero, with `max_prefix_warning_threshold=100`. An existing warning-only or automatic-restart policy is rejected. |
| Traditional BGP | Not supported. Traditional templates automatically originate loopback/VLAN networks and do not provide this maximum-prefix and export-policy contract. Install the switch with `frrMode: Unified` in its [base configuration](provisioning.md#base-configuration). |
| Legacy DHCPv4 | `VLAN|VlanN.dhcp_servers@`. Create/update, then a journaled relay restart and verification of the actual per-VLAN process arguments. |
| Native DHCPv4 | `DHCPV4_RELAY|VlanN.dhcpv4_servers@` when `has_sonic_dhcpv4_relay=True`. Dynamic consumer; supports default and non-default VRFs on the same SVI. Native applied-configuration readback is not available, so runtime stays unverified rather than inferred from process presence. |
| DHCPv6 | `DHCP_RELAY|VlanN.dhcpv6_servers@`. Default VRF only. Create/update, then a journaled restart and startup-configuration verification. Non-default VRFs are rejected. |

The `@` suffix is raw Redis list serialization. YANG models and consumers use the field names without it. IPv6 destinations are not written to `VLAN.dhcpv6_servers`, because the SONiC IPv6 relay consumer reads `DHCP_RELAY`.

## Staged peer activation

A generation can create a peer with `adminState: Up`. The switchlet [does the
steps itself](switchlet.md#vxlan-evpn-and-dhcp-relay), inside one transaction:

1. It writes the peer shut down, with its complete address-family, limit and filter policy.
2. It reads the actual FRR configuration and requires the peer to be shut down there, with matching ASN and source address, exact AF activation, hard maximum-prefix, explicit networks and exact outbound prefix lists. Missing or stale evidence fails the generation.
3. It sets the peer to `Up`.

Runtime verification checks the resulting FRR configuration independently of CONFIG_DB. The peer does not need to establish a session to prove its administrative configuration.

Rules for policy changes:

- Global BGP policy changes require all CONFIG_DB peers to be Down, no dynamic groups, **and** all runtime neighbors in the target instance to be shut down in FRR. Runtime-only neighbors count too.
- Peer policy writes also check actual FRR shutdown.
- You cannot shut down an Up peer and edit its policy in the same request.
- A change to the policy of a peer that is already enabled is refused: set it to `Down` in a generation of its own first. The only exception is [`bfd`](#bfd).

### Admin state of an adopted peer

A peer that was on the switch before its `SwitchBGPPeer` is adopted with the admin state it has. You can change `adminState` once a generation that declared the state on the switch is applied. From then on the admin state belongs to the operator.

The switchlet refuses the generation with reason `ForeignConflict`, and the peer stays as it is, if:

- the first generation with the peer declares another state than the switch has;
- somebody changed the state on the switch after the peer was adopted.

In both cases, first set `adminState` to the state on the switch and wait until the generation is applied. Then set it to the state you want.

```yaml
# SwitchBGP spec (switchRef and managementPolicy omitted)
vrf: default
localASN: 65000
routerID: 192.0.2.1
prefixes: []
```

```yaml
# SwitchBGPPeer spec
vrf: default
address: 2001:db8::2
remoteASN: 65001
localAddress: 2001:db8::1
addressFamilies: [ipv4Unicast, ipv6Unicast]
adminState: Down
maxPrefixes: 1000
```

## BFD

BFD notices within about a second that the path to a neighbor is broken,
also if the link stays up. Without it, the BGP session ends only when the hold
time is over.

```yaml
# SwitchBGPPeer spec
bfd:
  enabled: true
```

| `bfd` | Effect |
| --- | --- |
| `enabled: true` | FRR runs BFD for the peer. |
| `enabled: false` | BFD is off. |
| left out | BFD that somebody else configured on the switch stays. BFD that this object turned on is turned off. |

The BFD timers are the defaults of FRR and cannot be set. BFD for static routes is not supported.

BFD needs unified FRR mode, as every `SwitchBGPPeer` does, and a running `bfdd` in the `bgp` container, which SONiC 202511 and 202611 start in that mode. The switchlet refuses to turn BFD on without it.

**Upgrade the switchlet first.** An older one does not report the capability `bgp-peer-bfd` in `SwitchConfig.status.driver.capabilities`. The operator then leaves `bfd` out of the `SwitchConfig`. The peer itself stays, and its `SwitchBGPPeer` reports `Ready=False` with reason `BFDNotSupportedBySwitchlet`. Do not downgrade the switchlet once it applied `bfd`: the older version does not know the field in its network journal, refuses the journal and applies no network configuration. Removing `bfd` first does not help, because the record keeps the field until the peer is deleted.

### Addresses that the firewall of SONiC blocks

SONiC's own firewall (`caclmgrd`) drops all BFD packets to some addresses of the switch. BGP still works there, so without BFD the session looks healthy. The switchlet refuses to turn BFD on if the local address of the session is one of them, and names the interface address that causes it:

| Interface | Blocked address | Example |
| --- | --- | --- |
| Port, port channel | The network address of the subnet | The lower address of a /31 or /127 |
| Loopback | The network address of the subnet | The address itself, with /32 or /128 |
| VLAN | The first host address of the subnet | `.1` of a /24 |

The addresses of all VRFs count. Without `localAddress`, the switchlet checks the switch's address in the subnet of the neighbor. If there is no such subnet, it cannot check.

- **The neighbor has the same problem.** In a /31, one of the two switches always has the lower address, so BFD cannot come up between two SONiC switches. Use a /30, or a /126 for IPv6, with its two host addresses. Only the side with the blocked address refuses; on the other side, BFD stays down.
- **BFD that is on already stays on.** The switchlet does not refuse it after an upgrade, so that the generation still applies, but BFD stays down. Check it with `show bfd peers` (see [Seeing the state](#seeing-the-state)).
- **Control-plane ACLs** (`ACL_TABLE` with type `CTRLPLANE`) make SONiC drop everything that they do not accept, BFD included, on every address. The switchlet does not check this.
- The switchlet does not change the firewall, and does not take rules into account that somebody added by hand: `caclmgrd` removes them when it builds its rules again.

### The hold time of the peer

The FRR of SONiC 202511 (10.4.1) ends the BGP session only 30 s after BFD failed, unless the peer has a hold time of its own. The default hold time does not count. With BFD on, the switchlet therefore also writes `keepalive` and `holdtime` to `BGP_NEIGHBOR|<vrf>|<IP>`: those of the BGP instance (`BGP_GLOBALS|<vrf>`), or 60 and 180, the defaults. These are the timers the peer uses anyway, so the running session is neither reset nor changed. If FRR uses others, the switchlet refuses and names them.

- The peer keeps these timers while BFD is on, also if those of the BGP instance change later.
- The switchlet removes them when BFD is turned off.
- Timers that somebody else set on the peer are never changed or removed. With a hold time of 3 or more, BFD works with them.
- BFD is refused, and nothing is written, if somebody else set the hold time of the peer or of the BGP instance to 0, or set only one of the peer's two fields: FRR would act on BFD 30 s late. Set both fields on the switch, with a hold time of at least 3, or remove both.
- If somebody changed the timers that the switchlet wrote, it refuses further changes to the peer until both are set back or removed.

The neighbor needs the same on its side. If it runs FRR 10.4 and is not managed by this operator, set its timers yourself, for example `neighbor <IP> timers 60 180`. Otherwise it keeps the routes for 30 s after BFD failed.

### Turning BFD on

This works on a running session, and the session stays up:

1. Turn it on on one side. BFD waits for the neighbor and does not touch the BGP session.
2. Turn it on on the other side. BFD comes up. From now on the BGP session ends when BFD fails.

`bfd` must be the only change to an enabled peer in its generation. If the new generation cannot be confirmed and is rolled back after BFD came up, the neighbor ends the BGP session once, for the reason below. It then comes back without BFD.

### Turning BFD off

::: warning
While BFD is up, FRR cannot turn it off without ending the BGP session: it reports BFD as down to the neighbor, and the neighbor resets the session. This holds for the FRR of SONiC 202511 (10.4.1) and 202611 (10.7.1).
:::

The switchlet therefore refuses `enabled: false`, and leaving `bfd` out, for an enabled peer whose BFD session is not down. The generation is rolled back and the session stays. Plan a short interruption:

1. Set the peer to `adminState: Down` and wait until the generation is applied.
2. Set `bfd.enabled: false` and wait again.
3. Set the peer to `adminState: Up`.
4. Turn BFD off on the other side. That needs no interruption any more.

This also works for a peer that was on the switch before its `SwitchBGPPeer`, see [Admin state of an adopted peer](#admin-state-of-an-adopted-peer). BFD that was on before the operator managed the peer is not turned off: change `bfd` of `BGP_NEIGHBOR|<vrf>|<IP>` on the switch.

After BFD was turned off, `bfd: "false"` stays in `BGP_NEIGHBOR|<vrf>|<IP>`, also if the peer had no such field before. It means the same as no field.

If BFD is down on an enabled peer, for example because the neighbor never had it, `enabled: false` is applied to the running session.

### Seeing the state

`RuntimeVerified` covers that FRR has BFD configured and `bfdd` runs, not that the BFD session is up: that needs the neighbor too. `kubectl sonic diff` shows the session as `bfdState` in the observed peer. The status of the `SwitchBGPPeer` does not have it, as it does not have the state of the BGP session. On the switch, use `docker exec bgp vtysh -c "show bfd peers"`.

BFD on SONiC runs in software in the `bgp` container. How much CPU time many sessions take on a slow switch is not measured.

### Validation rules

- The optional `localAddress` must exist on an L3 interface in the same VRF and have the same family as the transport.
- ASNs are nonzero uint32. Changing the local ASN is not supported by the SONiC consumer.
- `routerID` must be a unicast IPv4 address.
- `vrf` is `default` or an existing `VrfNAME` of at most 15 characters.
- The following are rejected: prefix removal, prefix reordering, inherited peer-group policy, conflicting unmanaged origination or import policy, and extra operator-reserved prefix-list entries.
- Unrelated fields are left untouched. The export filter only protects peers that reference it.

## DHCP relay

```yaml
vlanID: 100
vrf: default
ipv4Servers: [192.0.2.2]
ipv6Servers: [2001:db8::2]
```

Requirements:

- The VLAN/SVI must exist, belong to the requested VRF, and have an address for each requested family.
- Server addresses are parsed strictly by version. Duplicate, IPv4-mapped, multicast, link-local, interface-scoped, unspecified, loopback and limited-broadcast addresses are rejected. Private IPv4 and IPv6 ULA addresses are allowed.
- At least one server list must be non-empty.
- Non-default VRFs are supported only for native IPv4 relay.
- DualToR, VNET and source/server-VRF overrides are not supported. The DHCP server feature conflicts with IPv4 relay management.

### Activation

Before the CAS, the shared engine records the original request, the expected fields, and full pre/post CONFIG_DB fingerprints. It records the activation as `Prepared`, then `Dispatched`, before running exactly:

```text
systemctl restart dhcp_relay.service
```

The restart callback is kept when replanning against the post-state, so recovery does not lose a required restart. Owned destination-list updates are allowed only when the durably recorded old value still matches; foreign values and drift are rejected. Removing a family's fields is not part of the additive lifecycle.

### Startup verification

The relay container's `docker_init.sh` renders its supervisor configuration from CONFIG_DB on every container start (IPv6 destinations do not appear in that file). To verify startup, the backend checks that:

- the desired fields and the full CONFIG_DB fingerprint are unchanged across the restart;
- the container ID and start timestamp differ from the recorded pre-launch identity;
- the installed supervisor configuration equals a fresh read-only render;
- the required relay process exists with the recorded PID, start time and argv;
- for legacy IPv4, the actual downstream VLAN and exact server arguments match;
- for IPv6, the program is present in the generated configuration and its process is running.

### Launch receipt

A private receipt at `<network-journal-dir>/relay-runtime/launch.json` records the expected relay configuration and pre-launch identity before the restart, and the verified container, generated-config hash and process hash afterwards.

- It is written by atomic rename with file and directory fsync, inside the network journal's writable persistent path (including under systemd `ProtectSystem`).
- Ensure preflight creates and validates the storage and probes write, file fsync, rename, cleanup and directory fsync before any CAS or activation dispatch. Existing launch evidence is preserved.
- Invalid, symlinked, malformed or read-only storage fails before any CONFIG_DB change or pending activation record. Reads never create storage.
- It contains fingerprints and identities only, not unrelated configuration or credentials.

Transaction and runtime fingerprints have different scopes:

- The engine checks the **full** CONFIG_DB for the pre/post CAS and for stability during activation.
- Long-lived receipts hash only relay configuration and its dependencies: relay tables and options, VLAN/member/SVI and upstream/loopback addressing, referenced VRFs, relay feature/mode metadata and port aliases. Unrelated static routes, unused VRFs and BGP settings do not invalidate `RuntimeReady` or trigger a restart. Generated-config and process/container identity checks still apply.

### Recovery

- After a lost response or switchlet crash, the engine does not replay a dispatched restart.
- Runtime verification can bind a fresh launch to the pre-dispatch receipt and unchanged relay inputs, or use a completed receipt.
- Failed or stale generation, missing processes, an unchanged container, or transaction DB drift keep the activation pending.
- No-op runtime proof avoids restarting an already verified relay.
- If dispatch happened before launch evidence could be recorded, recovery fails closed and requires operator inspection.

### What "verified" means

- IPv6 `RuntimeVerified` means **startup configuration and activation evidence**, not per-destination telemetry or forwarding success.
- A mixed native IPv4/IPv6 restart can prove shared startup with both processes; the observation still states that native IPv4 applied-config readback is unavailable.
- Native IPv4-only dynamic updates stay runtime-unverified until such readback exists.
- A process-only observation is never presented as a forwarding test.

## Runtime commands

All read-only commands are fixed. No request field is passed into argv, and no shell is evaluated.

```text
docker exec bgp supervisorctl status
docker exec bgp vtysh -c "show running-config"
docker exec bgp vtysh -c "show bgp vrf all summary json"
docker exec bgp vtysh -c "show bfd peers json"
docker exec dhcp_relay ps -eo args=
docker inspect --format <fixed identity JSON template> dhcp_relay
docker exec dhcp_relay cat /etc/supervisor/conf.d/docker-dhcp-relay.supervisord.conf
docker exec dhcp_relay sonic-cfggen -d -t /usr/share/sonic/templates/docker-dhcp-relay.supervisord.conf.j2
docker exec dhcp_relay python3 -c <fixed read-only numeric /proc PID/argv/start-time query>
```

| Operation | Limit |
| --- | --- |
| Each read | 4-second deadline, bounded output, bounded by the caller's deadline |
| Relay restart | 60-second deadline |
| Activation | 100-second budget, bounded by the engine deadline |

Raw FRR configuration and stderr are never returned, because they can contain credentials. Structured observations contain verification flags, peer states and `forwardingTested=false`.

## Tested hardware and known limitations

| Item | Value |
| --- | --- |
| Platform | Dell Z9100 |
| SONiC | `SONiC.202511.1217682-4784cca11` |
| FRR | 10.4.1 |

The switch was inspected read-only. It ran traditional `bgpcfgd`, with the unified consumer installed but inactive, and had no BGP instance or relay forwarding configured. No configuration was deployed to it.

Automated coverage: unit tests cover strict parsing, native mappings, both BGP AFs, FRR preflight, stale Redis-only shutdown, exact limits and filters, the relay command sequence, launch-receipt durability and drift. Integration tests run the real planners and shared engine against a disposable Redis, replacing only fixed external command execution. They cover staged Down-to-Up, stale-policy rejection, legacy IPv4/IPv6/dual-stack create and update, recovery from a lost restart response without replay, no-op behavior, relay readiness surviving an unrelated VRF change without restart, and malformed or read-only receipt storage causing no CONFIG_DB change and no pending dispatch.

Not tested on hardware: live peer advertisements, DHCP lease exchange, traffic or VRF isolation, service restarts and live persistence. Configuration evidence and forwarding tests are separate.

Not supported:

- translating populated traditional BGP configuration;
- advanced routing and relay options;
- BGP authentication;
- IPv6 relay in a non-default VRF;
- per-target applied-config telemetry for native dynamic IPv4 relay;
- destructive cleanup;
- automatic replay of uncertain commands.

### SONiC behavior notes

These SONiC 202511 behaviors shaped the implementation:

- The unified `frrcfgd` handles global, neighbor-AF, network and prefix-set fields dynamically and renders the same fields on restart (`bgpd.conf.db*.j2`).
- Traditional `bgpcfgd` subscribes to a limited set of updates, and its `bgpd.main.conf.j2` template automatically originates networks.
- `dhcp_relay.service` runs `dhcp_relay.sh`; the container's `docker_init.sh` regenerates supervisor config with `sonic-cfggen -d` and then starts supervisor.
- The DHCPv6 relay loads `DHCP_RELAY` at startup. The native DHCPv4 relay consumes `DHCPV4_RELAY` dynamically and defaults the server VRF to the SVI VRF. (Based on the upstream [sonic-dhcp-relay](https://github.com/sonic-net/sonic-dhcp-relay) release branch, not on verification of the installed binary.)
- The host `config` CLI plugin for DHCP relay writes the supported tables and restarts the service, except for native IPv4. The legacy `config vlan dhcp_relay add` command writes IPv6 servers into `VLAN`, which the IPv6 template does not read, and mixed-family batches depend on the family of the last address. The operator does not use this CLI.
- FRR 10.4.1 renders a `shutdown` line for a shut-down peer but no explicit `no neighbor ... shutdown` for an enabled peer.
