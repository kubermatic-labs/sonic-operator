// SPDX-License-Identifier: Apache-2.0

package switchlet

import (
	"fmt"
	"net/netip"
	"slices"
	"strconv"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
)

// The switchlet sends a generation as one transaction, which has 45 s to
// apply and verify. A generation above these limits is refused before
// anything is written, rather than applied and rolled back for lack of time.
//
// NOT MEASURED ON HARDWARE. maxEVPNSingleEntries is the limit
// for the kinds the switchlet checks one at a time, with the estimate it is
// based on (about 16 container commands per entry). L2VNIs are checked
// together, so they have their own limit, the number of mappings one
// SwitchEVPN can advertise. Enabling new peers at the end of the generation
// (internal/switchlet/peerstaging) adds about 12 commands whatever the number of
// peers: a first generation with one L2VNI and 6 BGP and EVPN peers runs 159
// commands in TestFirstGenerationCommandBudget, about 40 s at the 0.25 s per
// command of the estimate. Raise them only with a measurement on a switch,
// or once the switchlet checks EVPN peers together too.
const (
	maxEVPNSingleEntries = swtypes.MaxEVPNSingleEntries
	maxL2VNIs            = swtypes.MaxL2VNIs
)

// evpnUnsupported names what of the EVPN sections is over the limits above.
func evpnUnsupported(spec *api.SwitchConfigSpec) []string {
	var parts []string
	single, vnis := len(spec.EVPNPeers), 0
	for _, v := range spec.VLANs {
		if v.L2VNI != nil {
			vnis++
		}
	}
	if spec.VXLAN != nil {
		single++
		if evpnDeclared(spec) {
			single++
		}
	}
	if single > maxEVPNSingleEntries {
		parts = append(parts, fmt.Sprintf("%d EVPN entries (vxlan, its EVPN advertisement and %d evpnPeers; at most %d fit into the time to apply a generation, because the switch checks them one at a time: reduce evpnPeers)", single, len(spec.EVPNPeers), maxEVPNSingleEntries))
	}
	if vnis > maxL2VNIs {
		parts = append(parts, fmt.Sprintf("%d vlans[].l2vni (at most %d in a generation)", vnis, maxL2VNIs))
	}
	return parts
}

// evpnDeclared reports whether spec holds an EVPN advertisement policy (a
// SwitchEVPN). The compiler writes evpnAdminState Down and no advertised
// L2VNI for a tunnel without one, which cannot be told from a Down
// SwitchEVPN without mappings. No entry is derived for either: there is
// nothing to write without a SwitchEVPN, and the second one advertises nothing.
func evpnDeclared(spec *api.SwitchConfigSpec) bool {
	if spec.VXLAN == nil {
		return false
	}
	return spec.VXLAN.EVPNAdminState == api.AdminStateUp || slices.ContainsFunc(spec.VLANs, func(v api.SwitchConfigVLAN) bool { return v.L2VNI != nil && v.L2VNI.Advertise })
}

// evpnRequest and evpnPeerRequest are the specs of an EVPN and an EVPNPeer
// request: the mappings the references name go with
// them, in the same order.
type evpnRequest struct {
	api.SwitchEVPNSpec `json:",inline"`
	Mappings           []swtypes.EVPNMappingSnapshot `json:"mappings,omitempty"`
}

type evpnPeerRequest struct {
	api.SwitchEVPNPeerSpec `json:",inline"`
	Mappings               []swtypes.EVPNMappingSnapshot `json:"mappings,omitempty"`
}

type addEntry func(kind, target string, spec any) error

// addVXLANTunnel adds the VXLANTunnel entry of spec.
func addVXLANTunnel(spec *api.SwitchConfigSpec, common api.NetworkResourceSpec, add addEntry) error {
	v := spec.VXLAN
	if v == nil {
		return nil
	}
	return add("VXLANTunnel", string(v.TunnelName), &api.SwitchVXLANTunnelSpec{NetworkResourceSpec: common, Name: v.TunnelName, SourceAddress: v.SourceAddress, EVPNNVO: v.EVPNNVO})
}

// addOverlay adds the EVPN, VLANVNI, EVPNPeer and DHCPRelay entries of spec.
// They follow the VLANs and the tunnel. EVPN comes before the L2VNIs: FRR
// refuses the RD and route targets of a VNI until advertise-all-vni is on, and
// SONiC's frrcfgd does not send them again. The EVPN entry names the L2VNIs, and
// after it the switchlet accepts no others until a generation changes the set.
func addOverlay(spec *api.SwitchConfigSpec, common api.NetworkResourceSpec, add addEntry) error {
	mappings, err := evpnMappings(spec)
	if err != nil {
		return err
	}
	advertised := make([]swtypes.EVPNMappingSnapshot, 0, len(mappings))
	for _, m := range mappings {
		if m.advertise {
			advertised = append(advertised, m.EVPNMappingSnapshot)
		}
	}
	if evpnDeclared(spec) {
		if len(advertised) == 0 {
			return fmt.Errorf("vxlan.evpnAdminState is Up, but no vlans[].l2vni has advertise: set it on the L2VNIs to advertise, or evpnAdminState to Down")
		}
		s := &evpnRequest{Mappings: advertised, SwitchEVPNSpec: api.SwitchEVPNSpec{NetworkResourceSpec: common, Tunnel: spec.VXLAN.TunnelName, MappingRefs: mappingRefs(advertised), AdminState: spec.VXLAN.EVPNAdminState}}
		if err := add("EVPN", "default", s); err != nil {
			return err
		}
	}
	for _, m := range mappings {
		s := &api.SwitchVLANVNISpec{NetworkResourceSpec: common, Tunnel: spec.VXLAN.TunnelName, VLANID: m.VLANID, VNI: m.VNI,
			RouteDistinguisher: api.RouteIdentifier(m.RouteDistinguisher), ImportRouteTargets: routeIdentifiers(m.ImportRouteTargets), ExportRouteTargets: routeIdentifiers(m.ExportRouteTargets)}
		if err := add("VLANVNI", l2VNITarget(spec, m.VLANID), s); err != nil {
			return err
		}
	}
	for _, p := range spec.EVPNPeers {
		addr, s, err := newEVPNPeerRequest(spec, common, p, mappings)
		if err != nil {
			return fmt.Errorf("evpnPeers[%s]: %w", p.Address, err)
		}
		if err := add("EVPNPeer", "default/"+addr, s); err != nil {
			return err
		}
	}
	return addDHCPRelays(spec, common, add)
}

// addDHCPRelays adds one DHCPRelay entry per VLAN with a relay.
func addDHCPRelays(spec *api.SwitchConfigSpec, common api.NetworkResourceSpec, add addEntry) error {
	for _, v := range vlansByID(spec) {
		if v.DHCPRelay == nil {
			continue
		}
		id := strconv.FormatUint(uint64(v.ID), 10)
		// The compiler accepts a relay outside the default VRF only next to
		// the VLAN interface in that VRF.
		vrf := api.NetworkVRFName(defaultVRF)
		for _, l := range spec.L3Interfaces {
			if l.Name == "Vlan"+id {
				vrf = vrfOrDefault(l.VRF)
			}
		}
		s := &api.SwitchDHCPRelaySpec{NetworkResourceSpec: common, VLANID: v.ID, VRF: vrf,
			IPv4Servers: append([]string(nil), v.DHCPRelay.IPv4Servers...), IPv6Servers: append([]string(nil), v.DHCPRelay.IPv6Servers...)}
		if err := add("DHCPRelay", id, s); err != nil {
			return err
		}
	}
	return nil
}

// evpnMapping is an L2VNI as the switchlet expects it next to a reference.
type evpnMapping struct {
	swtypes.EVPNMappingSnapshot
	advertise bool
}

// l2VNITarget is the target of the VLANVNI entry of a VLAN.
func l2VNITarget(spec *api.SwitchConfigSpec, vlan uint32) string {
	return string(spec.VXLAN.TunnelName) + "/" + strconv.FormatUint(uint64(vlan), 10)
}

// evpnMappings returns the L2VNIs of spec ordered by VLAN ID.
//
// The SwitchConfig does not carry the name, UID and generation of the
// SwitchVLANVNI an L2VNI was compiled from. The switchlet uses the UID to find
// the mapping's record, so it is the owner of the VLANVNI entry. It also
// keeps the snapshots of the EVPN entry and takes any difference for a change of
// the set, which needs every peer down: the name depends only on the VLAN, and
// the generation is constant.
func evpnMappings(spec *api.SwitchConfigSpec) ([]evpnMapping, error) {
	var out []evpnMapping
	for _, v := range vlansByID(spec) {
		if v.L2VNI == nil {
			continue
		}
		if spec.VXLAN == nil {
			return nil, fmt.Errorf("vlans[%d].l2vni needs the vxlan section, which is missing", v.ID)
		}
		out = append(out, evpnMapping{advertise: v.L2VNI.Advertise, EVPNMappingSnapshot: swtypes.EVPNMappingSnapshot{
			Name: "vlan-" + strconv.FormatUint(uint64(v.ID), 10), UID: OwnerID("VLANVNI", l2VNITarget(spec, v.ID)), Generation: 1,
			Tunnel: string(spec.VXLAN.TunnelName), VLANID: v.ID, VNI: v.L2VNI.VNI, RouteDistinguisher: string(v.L2VNI.RouteDistinguisher),
			ImportRouteTargets: routeTargets(v.L2VNI.ImportRouteTargets), ExportRouteTargets: routeTargets(v.L2VNI.ExportRouteTargets),
		}})
	}
	return out, nil
}

// newEVPNPeerRequest derives the EVPNPeer request of p and its canonical
// address. What the SwitchConfig does not repeat in evpnPeers, the remote
// ASN and the mappings of a Leaf, is recovered or refused, never guessed.
func newEVPNPeerRequest(spec *api.SwitchConfigSpec, common api.NetworkResourceSpec, p api.SwitchConfigEVPNPeer, mappings []evpnMapping) (string, *evpnPeerRequest, error) {
	addr, err := netip.ParseAddr(string(p.Address))
	if err != nil {
		return "", nil, fmt.Errorf("invalid address")
	}
	i := slices.IndexFunc(spec.BGPPeers, func(b api.SwitchConfigBGPPeer) bool {
		other, err := netip.ParseAddr(string(b.Address))
		return err == nil && other == addr && vrfOrDefault(b.VRF) == defaultVRF
	})
	if i < 0 {
		return "", nil, fmt.Errorf("bgpPeers has no such peer in the default VRF; add it")
	}
	bgp := spec.BGPPeers[i]
	local, err := netip.ParseAddr(string(p.LocalAddress))
	if err != nil {
		return "", nil, fmt.Errorf("invalid localAddress")
	}
	if other, err := netip.ParseAddr(string(bgp.LocalAddress)); err != nil || other != local {
		return "", nil, fmt.Errorf("localAddress %s differs from %q in bgpPeers; use the same", p.LocalAddress, bgp.LocalAddress)
	}
	out := &evpnPeerRequest{SwitchEVPNPeerSpec: api.SwitchEVPNPeerSpec{NetworkResourceSpec: common, Role: p.Role, VRF: defaultVRF, Address: p.Address,
		RemoteASN: bgp.RemoteASN, LocalAddress: p.LocalAddress, AdminState: p.AdminState}}
	if p.Role == "Transit" {
		out.ImportRouteTargets, out.ExportRouteTargets = slices.Clone(p.ImportRouteTargets), slices.Clone(p.ExportRouteTargets)
		return addr.String(), out, nil
	}
	if out.Mappings, err = leafMappings(p, mappings); err != nil {
		return "", nil, err
	}
	out.MappingRefs = mappingRefs(out.Mappings)
	return addr.String(), out, nil
}

// leafMappings returns the L2VNIs a Leaf peer was compiled from. The
// SwitchConfig holds only the union of their route targets. A route target
// belongs to one L2VNI of a switch, so the union names the L2VNIs exactly;
// any other set of route targets is refused.
func leafMappings(p api.SwitchConfigEVPNPeer, mappings []evpnMapping) ([]swtypes.EVPNMappingSnapshot, error) {
	owner := map[string]uint32{}
	for _, m := range mappings {
		for _, rt := range slices.Concat(m.ImportRouteTargets, m.ExportRouteTargets) {
			if other, ok := owner[rt]; ok && other != m.VLANID {
				return nil, fmt.Errorf("route target %s belongs to the L2VNIs of VLAN %d and VLAN %d; give each L2VNI its own", rt, other, m.VLANID)
			}
			owner[rt] = m.VLANID
		}
	}
	selected := map[uint32]bool{}
	want := func(direction string, rts []api.RouteIdentifier) (map[string]bool, error) {
		out := map[string]bool{}
		for _, rt := range rts {
			vlan, ok := owner[string(rt)]
			if !ok {
				return nil, fmt.Errorf("%s route target %s belongs to no vlans[].l2vni; a Leaf peer takes its route targets from the L2VNIs", direction, rt)
			}
			out[string(rt)], selected[vlan] = true, true
		}
		return out, nil
	}
	imports, err := want("import", p.ImportRouteTargets)
	if err != nil {
		return nil, err
	}
	exports, err := want("export", p.ExportRouteTargets)
	if err != nil {
		return nil, err
	}
	var out []swtypes.EVPNMappingSnapshot
	for _, m := range mappings {
		if !selected[m.VLANID] {
			continue
		}
		for _, side := range []struct {
			name string
			have map[string]bool
			rts  []string
		}{{"import", imports, m.ImportRouteTargets}, {"export", exports, m.ExportRouteTargets}} {
			for _, rt := range side.rts {
				if !side.have[rt] {
					return nil, fmt.Errorf("it has only some route targets of the L2VNI of VLAN %d: %s route target %s is missing", m.VLANID, side.name, rt)
				}
				delete(side.have, rt)
			}
		}
		out = append(out, m.EVPNMappingSnapshot)
	}
	// What is left is a route target of a selected L2VNI in the other
	// direction.
	for direction, left := range map[string]map[string]bool{"import": imports, "export": exports} {
		for rt := range left {
			return nil, fmt.Errorf("route target %s is no %s route target of the L2VNI of VLAN %d", rt, direction, owner[rt])
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("a Leaf peer needs the route targets of at least one vlans[].l2vni")
	}
	return out, nil
}

func mappingRefs(mappings []swtypes.EVPNMappingSnapshot) []api.NetworkSwitchReference {
	out := make([]api.NetworkSwitchReference, len(mappings))
	for i, m := range mappings {
		out[i].Name = m.Name
	}
	return out
}

func routeTargets(rts []api.RouteIdentifier) []string {
	out := make([]string, len(rts))
	for i, rt := range rts {
		out[i] = string(rt)
	}
	slices.Sort(out)
	return out
}

func routeIdentifiers(rts []string) []api.RouteIdentifier {
	out := make([]api.RouteIdentifier, len(rts))
	for i, rt := range rts {
		out[i] = api.RouteIdentifier(rt)
	}
	return out
}

func vlansByID(spec *api.SwitchConfigSpec) []api.SwitchConfigVLAN {
	return slices.SortedFunc(slices.Values(spec.VLANs), func(a, b api.SwitchConfigVLAN) int { return int(a.ID) - int(b.ID) })
}

// vlanObserved reports whether spec.ownership says that the generation does
// not manage the VLAN itself. Such a VLAN is in spec.vlans only for its
// L2VNI or DHCP relay: it gets no VLAN entry, like the VLAN of an Observe
// SwitchVLAN, or without one.
func vlanObserved(spec *api.SwitchConfigSpec, id uint32) bool {
	if spec.Ownership == nil {
		return false
	}
	name := api.OwnershipKey("Vlan" + strconv.FormatUint(uint64(id), 10))
	return slices.ContainsFunc(spec.Ownership.Observed, func(t api.SwitchConfigObservedTable) bool {
		return t.Table == kindVLAN && (len(t.Keys) == 0 || slices.Contains(t.Keys, name))
	})
}
