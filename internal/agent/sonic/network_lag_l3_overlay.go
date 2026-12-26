// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"fmt"
	"net/netip"
	"strconv"
	"strings"
)

// lagL3OverlayGrammar accepts the VXLAN, EVPN and MLAG rows that can stay
// next to a routed interface or a LAG member: exactly the shapes that the
// VXLANTunnel, VLANVNI, EVPNPeer and MLAG planners write. Such a row names a
// port only in the fields the caller has compared with the interface (an MLAG
// peer link or member); a row with any other field, or with a value that is
// no such name, cannot be judged and is refused.
//
//nolint:gocyclo // One case per table; each is a plain shape check.
func lagL3OverlayGrammar(key string, fields map[string]string) error {
	parts := strings.Split(key, "|")
	table := parts[0]
	bad := fmt.Errorf("unsupported %s grammar or fields", table)
	// only reports whether every field is one of names, and the first
	// required ones are set.
	only := func(required int, names ...string) bool {
		known := 0
		for i, name := range names {
			value, ok := fields[name]
			if ok {
				known++
			}
			if i < required && value == "" {
				return false
			}
		}
		return known == len(fields)
	}
	evpnRow := func(n int) bool {
		return len(parts) == n && parts[1] == "default" && parts[2] == evpnAF && lagL3OverlayNumber(parts[3], 16777215)
	}
	ok := false
	switch table {
	case "VXLAN_TUNNEL":
		ok = len(parts) == 2 && evpnName.MatchString(parts[1]) && only(1, "src_ip") && lagL3OverlayAddress(fields["src_ip"])
	case "VXLAN_EVPN_NVO":
		ok = len(parts) == 2 && evpnName.MatchString(parts[1]) && only(1, "source_vtep") && evpnName.MatchString(fields["source_vtep"])
	case "VXLAN_TUNNEL_MAP":
		ok = len(parts) == 3 && evpnName.MatchString(parts[1]) && only(2, "vlan", "vni") && lagL3InterfaceTable(fields["vlan"]) == "VLAN_INTERFACE" && lagL3OverlayNumber(fields["vni"], 16777215)
	case "BGP_GLOBALS_EVPN_VNI":
		ok = evpnRow(4) && only(1, "route-distinguisher") && evpnRD(fields["route-distinguisher"]) == nil
	case "BGP_GLOBALS_EVPN_VNI_RT":
		value := fields["route-target-type"]
		ok = evpnRow(5) && evpnRD(parts[4]) == nil && only(1, "route-target-type") && (value == "import" || value == "export" || value == "both")
	case "EXTENDED_COMMUNITY_SET":
		ok = len(parts) == 2 && evpnPolicyName.MatchString(parts[1]) && only(3, "set_type", "match_action", "community_member@")
	case "ROUTE_MAP":
		// A route map can match on an interface. Only the maps of the
		// operator's EVPN peers, which match a community, are known not to.
		ok = len(parts) == 3 && evpnPolicyName.MatchString(parts[1]) && lagL3OverlayNumber(parts[2], 65535) && only(1, "route_operation", "match_ext_community") && (fields["match_ext_community"] == "" || fields["match_ext_community"] == parts[1])
	case "MCLAG_DOMAIN":
		ok = len(parts) == 2 && lagL3OverlayNumber(parts[1], 4095) && only(3, "source_ip", "peer_ip", "peer_link", "keepalive_interval", "session_timeout") && lagL3PortChannelName.MatchString(fields["peer_link"])
	case "MCLAG_INTERFACE":
		ok = len(parts) == 3 && lagL3OverlayNumber(parts[1], 4095) && lagL3PortChannelName.MatchString(parts[2]) && only(1, "if_type") && fields["if_type"] == "PortChannel"
	}
	if !ok {
		return bad
	}
	return nil
}

func lagL3OverlayAddress(value string) bool {
	a, err := netip.ParseAddr(value)
	return err == nil && a.Is4()
}

// lagL3OverlayNumber reports whether value is a canonical number in 1..limit.
func lagL3OverlayNumber(value string, limit uint64) bool {
	n, err := strconv.ParseUint(value, 10, 32)
	return err == nil && n >= 1 && n <= limit && strconv.FormatUint(n, 10) == value
}
