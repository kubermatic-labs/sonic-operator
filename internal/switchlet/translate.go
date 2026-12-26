// SPDX-License-Identifier: Apache-2.0

package switchlet

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"sort"
	"strconv"
	"strings"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/host"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
)

// SupportedSchemaVersions are the spec.schemaVersion values this switchlet
// applies. It is reported in status.supportedSchemaVersions, and the compiler
// never emits a version that is not listed there.
var SupportedSchemaVersions = []int32{1}

// supportedKinds are the kinds the switchlet derives from a
// SwitchConfig spec. Every other section of the spec is refused as a whole
// (ErrUnsupported): nothing of such a generation is applied.
var supportedKinds = []string{"System", "Management", "Port", "PortChannel", "VRF", "L3Interface", "StaticRoute", "BGP", "BGPPeer", kindVLAN,
	"VXLANTunnel", "VLANVNI", "EVPN", "EVPNPeer", "DHCPRelay", kindMLAG,
	"ACLPolicy", "ACLBinding", "QoSMap", "Scheduler", "QoSBinding", "BufferPool", "BufferProfile", "BufferPG", "BufferQueue"}

// kindVLAN is the VLAN kind, and also its CONFIG_DB table. defaultVRF is the
// name of the default VRF.
const (
	kindVLAN   = "VLAN"
	defaultVRF = "default"
)

// OwnerPrefix starts every owner ID the switchlet derives. The manager's push
// delivery uses source object UIDs instead; a switch whose journals hold
// those is not taken over by the switchlet (see PushDeliveryClaims).
const OwnerPrefix = "switchlet-"

// OwnerID is the owner of the object of kind with target in the network
// journal. It depends only on what the object configures, not on a
// Kubernetes object, so the same configuration keeps its owner across
// generations and SwitchConfig objects.
func OwnerID(kind, target string) string {
	sum := sha256.Sum256([]byte(kind + "|" + target))
	return OwnerPrefix + hex.EncodeToString(sum[:])[:40]
}

// SupportedKind reports whether the switchlet derives entries of kind.
func SupportedKind(kind string) bool {
	for _, k := range supportedKinds {
		if k == kind {
			return true
		}
	}
	return false
}

// UnsupportedError lists the parts of a spec that this switchlet cannot
// apply. A generation with any of them is not applied at all.
type UnsupportedError struct{ Parts []string }

func (e *UnsupportedError) Error() string {
	return fmt.Sprintf("this switchlet does not apply %s yet; nothing of the generation was applied", strings.Join(e.Parts, ", "))
}

// SchemaSupported reports whether version is in SupportedSchemaVersions.
func SchemaSupported(version int32) bool {
	for _, v := range SupportedSchemaVersions {
		if v == version {
			return true
		}
	}
	return false
}

// ownershipFieldShared mirrors the manager's delivery: the observed keys of
// these tables are not sent, because delivered kinds own fields of them.
var ownershipFieldShared = map[string]bool{kindVLAN: true, "ACL_TABLE": true}

// ReferencedSecretKeys returns the keys of the switch's Secret that spec
// refers to.
func ReferencedSecretKeys(spec *api.SwitchConfigSpec) []string {
	keys := map[string]bool{}
	add := func(k api.SwitchSecretKey) {
		if k != "" {
			keys[string(k)] = true
		}
	}
	if s := spec.System; s != nil && s.SNMP != nil {
		add(s.SNMP.CommunitySecretKey)
		for _, u := range s.SNMP.Users {
			add(u.AuthPasswordSecretKey)
			add(u.PrivPasswordSecretKey)
		}
	}
	for _, p := range spec.BGPPeers {
		add(p.PasswordSecretKey)
	}
	out := make([]string, 0, len(keys))
	for k := range keys {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// SecretValues are values of the switch's own Secret.
type SecretValues struct {
	// Values holds the value of each of ReferencedSecretKeys.
	Values map[string][]byte
	// Version is the Secret's resourceVersion.
	Version string
}

// value returns the value of a referenced key. Its error never carries one.
func (s *SecretValues) value(key api.SwitchSecretKey) (host.Credential, error) {
	if s == nil || len(s.Values[string(key)]) == 0 {
		return "", fmt.Errorf("the key %q of the switch's Secret is missing or empty", key)
	}
	return host.Credential(s.Values[string(key)]), nil
}

// Translate derives the delivery of one SwitchConfig generation: one request
// per object of a supported kind, with the same spec the manager's push
// delivery sends for an equivalent device object, and the ownership section.
// secrets holds the values of ReferencedSecretKeys; it may be nil when there
// are none. The entries hold those values: never log or report them.
//
// The claims list every entry and, for each delivered kind the switchlet
// does not derive, the kind claim, so that a switchlet generation never
// deletes configuration of a kind it cannot write.
func Translate(sc *api.SwitchConfig, confirmedOwnership int64, secrets *SecretValues) (*agent.SwitchConfigDelivery, error) {
	spec := &sc.Spec
	if !SchemaSupported(spec.SchemaVersion) {
		return nil, fmt.Errorf("spec.schemaVersion %d is not supported; supported: %v", spec.SchemaVersion, SupportedSchemaVersions)
	}
	if parts := unsupportedParts(spec); len(parts) > 0 {
		return nil, &UnsupportedError{Parts: parts}
	}
	d := &agent.SwitchConfigDelivery{SwitchConfigUID: string(sc.UID), Generation: sc.Generation, RequireTransaction: true}
	common := api.NetworkResourceSpec{SwitchRef: api.NetworkSwitchReference{Name: sc.Name}, ManagementPolicy: api.NetworkManagementPolicyManage}
	add := func(kind, target string, s any) error {
		raw, err := json.Marshal(s)
		if err != nil {
			return err
		}
		d.Entries = append(d.Entries, agent.SwitchConfigEntry{
			Source:  kind + "/" + target,
			Network: &agent.NetworkRequest{Kind: kind, OwnerID: OwnerID(kind, target), Spec: raw},
		})
		return nil
	}
	// The entries are in the order of the push delivery, except for the VLANs.
	if err := addHostAndPorts(sc, common, secrets, add); err != nil {
		return nil, err
	}
	for _, pc := range spec.PortChannels {
		s := &api.SwitchPortChannelSpec{NetworkResourceSpec: common, Name: pc.Name, Members: append([]string(nil), pc.Members...), LACPMode: pc.LACPMode, AdminState: pc.AdminState}
		if pc.MinLinks != nil {
			s.MinLinks = *pc.MinLinks
		}
		if pc.FastRate != nil {
			s.FastRate = *pc.FastRate
		}
		if pc.MTU != nil {
			s.MTU = *pc.MTU
		}
		if err := add("PortChannel", pc.Name, s); err != nil {
			return nil, err
		}
	}
	// Unlike push delivery, which stages the entries of a new VLAN over
	// several rounds, the switchlet sends one generation: a VLAN comes before
	// its VLAN interface, which the agent refuses without the VLAN.
	if err := addVLANs(spec, add); err != nil {
		return nil, err
	}
	for _, v := range spec.VRFs {
		if err := add("VRF", v.Name, &api.SwitchVRFSpec{NetworkResourceSpec: common, Name: v.Name}); err != nil {
			return nil, err
		}
	}
	for _, l := range spec.L3Interfaces {
		s := &api.SwitchL3InterfaceSpec{NetworkResourceSpec: common, Name: l.Name, VRF: vrfOrDefault(l.VRF), Addresses: append([]api.NetworkInterfaceAddress(nil), l.Addresses...)}
		if err := add("L3Interface", l.Name, s); err != nil {
			return nil, err
		}
	}
	for _, r := range spec.StaticRoutes {
		hops := append([]api.StaticRouteNextHop(nil), r.NextHops...)
		for i := range hops {
			if hops[i].Distance == 0 {
				hops[i].Distance = 1
			}
		}
		vrf := vrfOrDefault(r.VRF)
		s := &api.SwitchStaticRouteSpec{NetworkResourceSpec: common, VRF: vrf, Prefix: r.Prefix, NextHops: hops}
		if err := add("StaticRoute", string(vrf)+"/"+string(r.Prefix), s); err != nil {
			return nil, err
		}
	}
	for _, b := range spec.BGP {
		vrf := vrfOrDefault(b.VRF)
		// The default backend keeps its original wire shape: no mode.
		s := &api.SwitchBGPSpec{NetworkResourceSpec: common, VRF: vrf, LocalASN: b.LocalASN, RouterID: b.RouterID, Prefixes: append([]api.NetworkPrefix(nil), b.Prefixes...)}
		if err := add("BGP", string(vrf), s); err != nil {
			return nil, err
		}
	}
	for _, p := range spec.BGPPeers {
		vrf := vrfOrDefault(p.VRF)
		addr, err := netip.ParseAddr(string(p.Address))
		if err != nil {
			return nil, fmt.Errorf("BGP peer %q: invalid address", p.Address)
		}
		s := &api.SwitchBGPPeerSpec{NetworkResourceSpec: common, VRF: vrf, Address: p.Address, RemoteASN: p.RemoteASN, LocalAddress: p.LocalAddress,
			AddressFamilies: append([]string(nil), p.AddressFamilies...), AdminState: p.AdminState, ImportPrefixes: append([]api.NetworkPrefix(nil), p.ImportPrefixes...)}
		if p.MaxPrefixes != nil {
			s.MaxPrefixes = *p.MaxPrefixes
		}
		if err := add("BGPPeer", string(vrf)+"/"+addr.String(), s); err != nil {
			return nil, err
		}
	}
	if err := addVXLANTunnel(spec, common, add); err != nil {
		return nil, err
	}
	if err := addOverlay(spec, common, add); err != nil {
		return nil, err
	}
	if err := addMLAG(spec, common, add); err != nil {
		return nil, err
	}
	if err := addTraffic(spec, common, add); err != nil {
		return nil, err
	}
	if err := agent.ValidateSwitchConfigDelivery(d); err != nil {
		return nil, err
	}
	d.Ownership = ownership(spec, d.Entries, confirmedOwnership)
	return d, agent.ValidateSwitchConfigDelivery(d)
}

// addVLANs adds one VLAN entry per VLAN of spec that the generation manages.
func addVLANs(spec *api.SwitchConfigSpec, add func(kind, target string, spec any) error) error {
	vlans, err := vlanRequests(spec)
	if err != nil {
		return err
	}
	for _, v := range vlans {
		if vlanObserved(spec, v.VLANID) {
			if len(v.Members) > 0 {
				return fmt.Errorf("VLAN %d has the member %s, but spec.ownership only observes the VLAN", v.VLANID, v.Members[0].InterfaceName)
			}
			continue
		}
		// The owner is keyed by the VLAN ID, not by the object that asked
		// for the VLAN: push delivery uses the SwitchVLAN UID, which the
		// SwitchConfig does not carry. Every SwitchVLAN that is ever
		// compiled to this VLAN ID therefore shares one record and one set
		// of owned members. That is safe only while every VLAN is Additive
		// (vlanReconcilePolicy), because the record then never removes
		// anything. Before Owned removal is enabled, the owner key must be
		// decided: with this key, an Owned generation would remove members
		// that an earlier, different SwitchVLAN of the same ID added.
		if err := add(kindVLAN, strconv.FormatUint(uint64(v.VLANID), 10), v); err != nil {
			return err
		}
	}
	return nil
}

// addHostAndPorts adds the System, Management and Port entries of sc.
func addHostAndPorts(sc *api.SwitchConfig, common api.NetworkResourceSpec, secrets *SecretValues, add func(kind, target string, spec any) error) error {
	hosts, err := hostRequests(sc, secrets)
	if err != nil {
		return err
	}
	for _, q := range hosts {
		if err := add(q.request.Kind, q.target, q.request); err != nil {
			return err
		}
	}
	for _, p := range sc.Spec.Ports {
		r, err := newPortRequest(common, p)
		if err != nil {
			return err
		}
		if r == nil {
			continue
		}
		if err := add("Port", p.Name, r); err != nil {
			return err
		}
	}
	return nil
}

// portRequest is the spec of a Port network request, as the manager's push
// delivery sends it for a SwitchInterface, without the fields the agent does
// not write (handle, and adminState when it is not managed).
type portRequest struct {
	api.NetworkResourceSpec `json:",inline"`
	NativeName              string `json:"nativeName"`
	// ManagedAdminState is "up" or "down", and set only when the generation
	// manages the admin state. The compiler puts adminState into a
	// SwitchConfig only for a SwitchInterface with the annotation
	// sonic.k8c.io/manage-admin-state, so its presence is that decision.
	ManagedAdminState string  `json:"managedAdminState,omitempty"`
	Speed             *uint32 `json:"speed,omitempty"`
	MTU               *uint32 `json:"mtu,omitempty"`
	FEC               string  `json:"fec,omitempty"`
}

// newPortRequest returns the Port request of p, or nil when p has no field
// of the Port kind: a port that is listed for its VLANs only is not owned.
func newPortRequest(common api.NetworkResourceSpec, p api.SwitchConfigPort) (*portRequest, error) {
	if p.AdminState == "" && p.Speed == nil && p.MTU == nil && p.FEC == "" {
		return nil, nil
	}
	r := &portRequest{NetworkResourceSpec: common, NativeName: p.Name, Speed: p.Speed, MTU: p.MTU, FEC: p.FEC}
	switch p.AdminState {
	case "":
	case api.AdminStateUp:
		r.ManagedAdminState = "up"
	case api.AdminStateDown:
		r.ManagedAdminState = "down"
	default:
		return nil, fmt.Errorf("%s: adminState must be Up or Down", p.Name)
	}
	return r, nil
}

// hostRequest is a host request and the target its owner is derived from.
type hostRequest struct {
	target  string
	request host.Request
}

// hostRequests derives the System and Management requests of sc. Unlike push
// delivery, whose requests carry the UIDs of the object and the Switch, the
// owner and target depend only on what is configured and on the switch's
// name, so the switch's host record stays valid across SwitchConfig objects.
//
// Errors are fixed strings: a request can hold SNMP credentials.
func hostRequests(sc *api.SwitchConfig, secrets *SecretValues) ([]hostRequest, error) {
	var out []hostRequest
	add := func(target string, q host.Request) error {
		q.Owner, q.Target = OwnerID(q.Kind, target), sc.Name
		if err := host.ValidateRequest(q); err != nil {
			if q.Kind == "System" {
				return errors.New("invalid system configuration: check spec.system and the values of the Secret keys it names")
			}
			return errors.New("invalid management configuration: check spec.management")
		}
		out = append(out, hostRequest{target: target, request: q})
		return nil
	}
	generation := strconv.FormatInt(sc.Generation, 10)
	// frrMode alone writes nothing (see Switchlet.checkRoutingMode).
	if s := sc.Spec.System; s != nil && (s.NTP != nil || s.SNMP != nil) {
		q := host.Request{Kind: "System", Revision: generation, System: &host.System{}}
		if n := s.NTP; n != nil {
			q.System.NTP = &host.NTP{Servers: append([]string{}, n.Servers...), AdminState: n.AdminState, DHCP: n.DHCP, ServerRole: n.ServerRole, SourceInterface: n.SourceInterface}
			if m := n.MakeStep; m != nil {
				q.System.NTP.MakeStep = &host.NTPMakeStep{ThresholdSeconds: m.ThresholdSeconds, Limit: m.Limit}
			}
		}
		if s.SNMP != nil {
			snmp, err := hostSNMP(s.SNMP, secrets)
			if err != nil {
				return nil, err
			}
			q.System.SNMP = snmp
			// The Secret's version, never a hash of a value, joins the
			// public revision, as in push delivery.
			if secrets != nil && secrets.Version != "" {
				q.Revision += "-secret-rv-" + secrets.Version
			}
		}
		if err := add("system", q); err != nil {
			return nil, err
		}
	}
	if m := sc.Spec.Management; m != nil {
		q := host.Request{Kind: "Management", Revision: generation, RollbackSeconds: int(m.RollbackSeconds), Management: &host.Management{Interface: m.Interface, MAC: m.MAC}}
		for _, a := range m.Addresses {
			q.Management.Addresses = append(q.Management.Addresses, host.Address{Prefix: string(a.Prefix), Gateway: string(a.Gateway)})
		}
		if err := add(m.Interface, q); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// hostSNMP resolves the Secret keys of the SNMP settings.
func hostSNMP(s *api.SwitchConfigSNMP, secrets *SecretValues) (*host.SNMP, error) {
	out := &host.SNMP{Location: s.Location, Contact: s.Contact}
	var err error
	if s.CommunitySecretKey != "" {
		if out.Community, err = secrets.value(s.CommunitySecretKey); err != nil {
			return nil, fmt.Errorf("system.snmp: %w", err)
		}
	}
	for _, u := range s.Users {
		user := host.SNMPUser{Name: u.Name, SecurityLevel: u.SecurityLevel, AuthProtocol: u.AuthProtocol, PrivProtocol: u.PrivProtocol}
		if user.AuthPassword, err = secrets.value(u.AuthPasswordSecretKey); err != nil {
			return nil, fmt.Errorf("system.snmp user %q: %w", u.Name, err)
		}
		if u.SecurityLevel == host.SNMPAuthPriv {
			if user.PrivProtocol == "" {
				user.PrivProtocol = "AES"
			}
			if user.PrivPassword, err = secrets.value(u.PrivPasswordSecretKey); err != nil {
				return nil, fmt.Errorf("system.snmp user %q: %w", u.Name, err)
			}
		}
		out.Users = append(out.Users, user)
	}
	return out, nil
}

// vlanReconcilePolicy is the reconcile policy of every VLAN the switchlet
// writes. Schema version 1 does not carry the policy of the SwitchVLAN a
// VLAN was compiled from, so the switchlet sends the push delivery's
// default: members are added, and a member that a later generation no
// longer lists stays on the switch. Additive never removes a member, so no
// foreign member can be lost. Authoritative is never sent: an authoritative
// VLAN goes through its own RPC (ReconcileVLANAuthority), which the
// switchlet does not serve, the compiler leaves such a SwitchVLAN out of the
// SwitchConfig, and the agent refuses a VLAN entry for a VLAN that holds
// authoritative ownership.
const vlanReconcilePolicy = api.VLANReconcilePolicyAdditive

// vlanRequest is the spec of a VLAN network request, field for field the
// one the manager's push delivery sends for a SwitchVLAN
// (controller.vlanNetworkRequest).
type vlanRequest struct {
	VLANID          uint32                  `json:"vlanID"`
	ReconcilePolicy api.VLANReconcilePolicy `json:"reconcilePolicy"`
	DeletionPolicy  api.VLANDeletionPolicy  `json:"deletionPolicy,omitempty"`
	Members         []api.SwitchVLANMember  `json:"members"`
}

// vlanRequests derives one VLAN request per entry of spec.vlans, with the
// members that spec.ports[].vlans and spec.portChannels[].vlans give it,
// ordered by VLAN ID and then by interface (Ethernet before PortChannel,
// by number).
func vlanRequests(spec *api.SwitchConfigSpec) ([]*vlanRequest, error) {
	byID := map[uint32]*vlanRequest{}
	var out []*vlanRequest
	for _, v := range spec.VLANs {
		if v.ID < 1 || v.ID > 4094 {
			return nil, fmt.Errorf("VLAN %d: the ID must be in 1-4094", v.ID)
		}
		if byID[v.ID] != nil {
			return nil, fmt.Errorf("VLAN %d is declared twice", v.ID)
		}
		r := &vlanRequest{VLANID: v.ID, ReconcilePolicy: vlanReconcilePolicy, Members: []api.SwitchVLANMember{}}
		byID[v.ID] = r
		out = append(out, r)
	}
	member := func(iface string, m *api.SwitchConfigVLANMembership) error {
		if m == nil {
			return nil
		}
		modes := map[uint32]string{}
		join := func(id uint32, mode string) error {
			r := byID[id]
			if r == nil {
				return fmt.Errorf("%s is a member of VLAN %d, which spec.vlans does not declare", iface, id)
			}
			if _, dup := modes[id]; dup {
				return fmt.Errorf("%s lists VLAN %d more than once", iface, id)
			}
			modes[id] = mode
			r.Members = append(r.Members, api.SwitchVLANMember{InterfaceName: iface, TaggingMode: mode})
			return nil
		}
		if m.Untagged != nil {
			if err := join(*m.Untagged, "untagged"); err != nil {
				return err
			}
		}
		for _, rg := range m.Tagged {
			first, last, err := parseVLANRange(rg)
			if err != nil {
				return fmt.Errorf("%s: %w", iface, err)
			}
			for id := first; id <= last; id++ {
				if err := join(id, "tagged"); err != nil {
					return err
				}
			}
		}
		return nil
	}
	for _, p := range spec.Ports {
		if err := member(p.Name, p.VLANs); err != nil {
			return nil, err
		}
	}
	for _, pc := range spec.PortChannels {
		if err := member(pc.Name, pc.VLANs); err != nil {
			return nil, err
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].VLANID < out[j].VLANID })
	for _, r := range out {
		sort.SliceStable(r.Members, func(i, j int) bool { return interfaceLess(r.Members[i].InterfaceName, r.Members[j].InterfaceName) })
	}
	return out, nil
}

// parseVLANRange parses "N" or "N-M" with 1 <= N <= M <= 4094.
func parseVLANRange(r api.VLANRange) (uint32, uint32, error) {
	lo, hi, isRange := strings.Cut(string(r), "-")
	first, err := strconv.ParseUint(lo, 10, 32)
	if err != nil {
		return 0, 0, fmt.Errorf("invalid VLAN range %q", r)
	}
	last := first
	if isRange {
		if last, err = strconv.ParseUint(hi, 10, 32); err != nil {
			return 0, 0, fmt.Errorf("invalid VLAN range %q", r)
		}
	}
	if first < 1 || last > 4094 || first > last {
		return 0, 0, fmt.Errorf("invalid VLAN range %q: IDs must be in 1-4094, in ascending order", r)
	}
	return uint32(first), uint32(last), nil
}

// interfaceLess orders Ethernet before PortChannel, and each by number.
func interfaceLess(a, b string) bool {
	split := func(s string) (string, int) {
		i := strings.IndexFunc(s, func(r rune) bool { return r >= '0' && r <= '9' })
		if i < 0 {
			return s, -1
		}
		n, err := strconv.Atoi(s[i:])
		if err != nil {
			return s, -1
		}
		return s[:i], n
	}
	pa, na := split(a)
	pb, nb := split(b)
	if pa != pb {
		return pa < pb
	}
	if na != nb {
		return na < nb
	}
	return a < b
}

func vrfOrDefault(v api.NetworkVRFName) api.NetworkVRFName {
	if v == "" {
		return defaultVRF
	}
	return v
}

// unsupportedParts names every section of spec the switchlet cannot apply.
func unsupportedParts(spec *api.SwitchConfigSpec) []string {
	var parts []string
	check := func(present bool, name string) {
		if present {
			parts = append(parts, name)
		}
	}
	// The compiler never sets the hostname: ZTP does.
	check(spec.System != nil && spec.System.Hostname != "", "system.hostname")
	check(len(spec.Breakouts) > 0, "breakouts")
	parts = append(parts, evpnUnsupported(spec)...)
	check(mlagModeUnknown(spec), "mlag.mode")
	parts = append(parts, unsupportedACLTables(spec)...)
	for _, p := range spec.BGPPeers {
		if p.PasswordSecretKey != "" {
			parts = append(parts, "bgpPeers["+string(vrfOrDefault(p.VRF))+"/"+string(p.Address)+"].passwordSecretKey")
		}
	}
	return parts
}

// ownership builds the ownership section: a claim per entry, the kind claim
// of every delivered kind the switchlet does not derive, and the observed
// and shared keys of spec.ownership.
func ownership(spec *api.SwitchConfigSpec, entries []agent.SwitchConfigEntry, confirmed int64) *agent.SwitchConfigOwnership {
	claims := map[string]bool{}
	for _, e := range entries {
		claims[agent.ClaimID(e.Network.Kind, e.Network.OwnerID)] = true
	}
	for _, kind := range deliveredKinds() {
		if !SupportedKind(kind) {
			claims[agent.KindClaim(kind)] = true
		}
	}
	if checkedMLAGClaim(spec) != "" {
		// Nothing of a section that is only checked is claimed as owned, but
		// MLAG configuration the switch has must not count as dropped.
		claims[agent.KindClaim(kindMLAG)] = true
	}
	out := &agent.SwitchConfigOwnership{ConfirmedGeneration: confirmed}
	for c := range claims {
		out.Claims = append(out.Claims, c)
	}
	sort.Strings(out.Claims)
	if o := spec.Ownership; o != nil {
		for _, t := range o.Observed {
			if ownershipFieldShared[string(t.Table)] {
				continue
			}
			table := agent.SwitchConfigObservedTable{Table: string(t.Table)}
			for _, k := range t.Keys {
				table.Keys = append(table.Keys, string(k))
			}
			out.Observed = append(out.Observed, table)
		}
		for _, k := range o.Shared {
			out.Shared = append(out.Shared, agent.SwitchConfigSharedKey{Table: string(k.Table), Key: string(k.Key), Fields: append([]string(nil), k.Fields...)})
		}
	}
	return out
}

// deliveredKinds lists the kinds written through SwitchConfig delivery.
func deliveredKinds() []string {
	all := []string{"PortChannel", "VRF", "L3Interface", "StaticRoute", "BGP", "BGPPeer", "DHCPRelay",
		"ACLPolicy", "ACLBinding", "QoSMap", "Scheduler", "QoSBinding",
		"BufferPool", "BufferProfile", "BufferPG", "BufferQueue", "VXLANTunnel", "VLANVNI", kindVLAN,
		"Port", "EVPN", "EVPNPeer", kindMLAG, "Management", "System"}
	out := all[:0:0]
	for _, k := range all {
		if agent.SwitchConfigDeliveredKind(k) {
			out = append(out, k)
		}
	}
	return out
}

// PushDeliveryClaims returns the claims of supported kinds among claims that
// were not written by a switchlet: their owner is a Kubernetes object UID
// from the manager's push delivery. The switchlet does not take such a
// switch over: its generations would conflict with those records, and its
// deletes would remove them.
func PushDeliveryClaims(claims []string) []string {
	var out []string
	for _, c := range claims {
		kind, owner, ok := strings.Cut(c, "/")
		if !ok || owner == "*" || !SupportedKind(kind) || strings.HasPrefix(owner, OwnerPrefix) {
			continue
		}
		out = append(out, c)
	}
	sort.Strings(out)
	return out
}

// confirmedOwnership returns the generation an operator confirmed with the
// annotation sonic.k8c.io/confirm-ownership, or 0.
func confirmedOwnership(sc *api.SwitchConfig) int64 {
	if v, ok := sc.Annotations[ConfirmOwnershipAnnotation]; ok {
		if g, err := strconv.ParseInt(v, 10, 64); err == nil && g > 0 {
			return g
		}
	}
	return 0
}

// ConfirmOwnershipAnnotation on a SwitchConfig confirms the claims of the
// named generation after the switch reported OwnershipUnknown. It is the
// same annotation the manager's delivery forwards.
const ConfirmOwnershipAnnotation = "sonic.k8c.io/confirm-ownership"
