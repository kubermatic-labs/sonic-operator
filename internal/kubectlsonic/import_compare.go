// SPDX-License-Identifier: Apache-2.0

package kubectlsonic

import (
	"encoding/json"
	"maps"
	"net"
	"net/netip"
	"slices"
	"strings"

	"github.com/kubermatic-labs/sonic-operator/internal/switchcommand"
)

// ImportExisting is an object in the cluster that is about configuration the
// switch reports. The fields are named by their path in the spec, never with
// their values.
type ImportExisting struct {
	Kind, Name, Policy string
	// Differs are fields with another value on the switch, OnlySwitch those
	// that the object leaves out, and OnlyObject those that the switch does
	// not have.
	Differs, OnlySwitch, OnlyObject []string
	// NotCompared are fields of the object that the import cannot compare,
	// because the switch does not report them.
	NotCompared []string
}

// Same reports whether the import found nothing that differs.
func (e *ImportExisting) Same() bool {
	return len(e.Differs)+len(e.OnlySwitch)+len(e.OnlyObject) == 0
}

const (
	importCommunityRef    = "snmp.communitySecretRef"
	importMappingRefs     = "mappingRefs"
	importMappingSelector = "mappingSelector"
	importMAC             = "mac"
)

// importNotOnSwitch are the spec fields that say nothing about the running
// configuration, or that a switch cannot report. The empty kind is for all.
var importNotOnSwitch = map[string][]string{
	"":           {"switchRef", "managementPolicy"},
	importPort:   {"handle", "adminState"}, // the admin state is an annotation's
	"VLAN":       {"reconcilePolicy", "deletionPolicy"},
	"Management": {"rollbackSeconds"},
	"MLAG":       {"peerSwitchRef"},
	"System":     {"dns.replaceDHCP"},
}

// importDefaults are the defaults of the CRDs, as JSON by kind and path. A
// field that is not set has the same meaning as one with its default. A test
// compares them with the CRDs.
var importDefaults = map[string]map[string]string{
	"System": {
		"ntp.adminState": `"enabled"`, "ntp.dhcp": `"enabled"`, "ntp.serverRole": `"disabled"`, "ntp.sourceInterface": `"eth0"`,
		"snmp.users[].authProtocol": `"SHA"`, "snmp.users[].securityLevel": `"authPriv"`,
	},
	"Management":  {"interface": `"eth0"`},
	"PortChannel": {"adminState": `"Up"`, "fastRate": `false`, "lacpMode": `"active"`, "minLinks": `1`, "mtu": `9100`},
	"L3Interface": {"vrf": `"default"`},
	"StaticRoute": {"vrf": `"default"`, "nextHops[].distance": `1`},
	"BGP":         {"vrf": `"default"`, "mode": `"Unified"`, "prefixes": `[]`},
	"BGPPeer":     {"vrf": `"default"`, "adminState": `"Down"`, "maxPrefixes": `1000`},
	"EVPN":        {"adminState": `"Down"`},
	"EVPNPeer":    {"vrf": `"default"`, "adminState": `"Down"`, "role": `"Leaf"`},
	"DHCPRelay":   {"vrf": `"default"`},
	"MLAG":        {"keepaliveInterval": `1`, "sessionTimeout": `30`},
	"Scheduler":   {"meterType": `"Bytes"`},
}

// importCompare compares the spec that the switch reports with the one of an
// object in the cluster.
func importCompare(obj switchcommand.ImportObject, reported, existing map[string]any, e *ImportExisting) {
	skip := map[string]bool{}
	for _, f := range slices.Concat(importNotOnSwitch[""], importNotOnSwitch[obj.Kind]) {
		skip[f] = true
	}
	if snmp, ok := existing["snmp"].(map[string]any); ok && obj.SNMPCommunity {
		// The switch says only that it has a community.
		skip[importCommunityRef] = true
		if snmp["communitySecretRef"] != nil {
			e.NotCompared = append(e.NotCompared, importCommunityRef)
		} else {
			e.OnlySwitch = append(e.OnlySwitch, importCommunityRef)
		}
	}
	if existing[importMappingSelector] != nil {
		// What a selector selects is not in the spec.
		skip[importMappingRefs], skip[importMappingSelector] = true, true
		e.NotCompared = append(e.NotCompared, importMappingSelector)
	}
	if obj.Kind == "Management" && existing[importMAC] != nil && existing[importMAC] != "" {
		// The MAC address is not in CONFIG_DB, and not in the report.
		skip[importMAC] = true
		e.NotCompared = append(e.NotCompared, importMAC)
	}
	c := importComparison{kind: obj.Kind, skip: skip, e: e}
	c.maps("", reported, existing)
}

type importComparison struct {
	kind string
	skip map[string]bool
	e    *ImportExisting
}

func (c *importComparison) maps(prefix string, reported, existing map[string]any) {
	fields := map[string]bool{}
	for f := range reported {
		fields[f] = true
	}
	for f := range existing {
		fields[f] = true
	}
	for _, f := range slices.Sorted(maps.Keys(fields)) {
		path := prefix + f
		if c.skip[path] {
			continue
		}
		a, aMap := reported[f].(map[string]any)
		b, bMap := existing[f].(map[string]any)
		if aMap && bMap {
			c.maps(path+".", a, b)
			continue
		}
		switch onSwitch, inObject := importCanonical(c.kind, path, reported[f]), importCanonical(c.kind, path, existing[f]); {
		case onSwitch == inObject:
		case inObject == "":
			c.e.OnlySwitch = append(c.e.OnlySwitch, path)
		case onSwitch == "":
			c.e.OnlyObject = append(c.e.OnlyObject, path)
		default:
			c.e.Differs = append(c.e.Differs, path)
		}
	}
}

// importCanonical returns a form of a value that is the same for values that
// mean the same, and empty for one that is not set or is the default. The
// order of a list has no meaning in any of the kinds.
func importCanonical(kind, path string, v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		if a, err := netip.ParseAddr(t); err == nil {
			t = a.String()
		} else if p, err := netip.ParsePrefix(t); err == nil {
			t = p.String()
		} else if m, err := net.ParseMAC(t); err == nil {
			t = m.String()
		}
		if t == "" {
			return ""
		}
		v = t
	case []any:
		items := make([]string, 0, len(t))
		for _, item := range t {
			items = append(items, importCanonical(kind, path+"[]", item))
		}
		if len(items) == 0 {
			return ""
		}
		slices.Sort(items)
		return "[" + strings.Join(items, ",") + "]"
	case map[string]any:
		fields := map[string]string{}
		for f, value := range t {
			if s := importCanonical(kind, path+"."+f, value); s != "" {
				fields[f] = s
			}
		}
		raw, _ := json.Marshal(fields)
		return string(raw)
	}
	raw, err := json.Marshal(v)
	if err != nil || string(raw) == importDefaults[kind][path] || string(raw) == "false" {
		return ""
	}
	return string(raw)
}
