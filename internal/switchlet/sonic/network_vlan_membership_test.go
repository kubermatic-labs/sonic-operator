// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"strings"
	"testing"

	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
)

func TestValidateVLANMembership(t *testing.T) {
	member := func(name, mode string) swtypes.VLANMember {
		return swtypes.VLANMember{InterfaceName: name, TaggingMode: mode}
	}
	for _, tc := range []struct {
		name    string
		id      uint32
		members []swtypes.VLANMember
		valid   bool
	}{
		{"Ethernet and PortChannel", 100, []swtypes.VLANMember{member("Ethernet0", "tagged"), member("PortChannel10", "untagged")}, true},
		{"no ID", 0, nil, false},
		{"bad ID", 4095, nil, false},
		{"other interface", 100, []swtypes.VLANMember{member("eth1", "tagged")}, false},
		{"bad mode", 100, []swtypes.VLANMember{member("Ethernet0", "bad")}, false},
		{"duplicate", 100, []swtypes.VLANMember{member("Ethernet0", "tagged"), member("Ethernet0", "untagged")}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := validateVLANMembership(&swtypes.VLAN{ID: tc.id, Members: tc.members}); (err == nil) != tc.valid {
				t.Fatalf("valid=%v: %v", tc.valid, err)
			}
		})
	}
}

// With two reasons to refuse a member, the one of the first VLAN by name is
// reported.
func TestVLANMemberRefusalOrder(t *testing.T) {
	x := newNetworkVLANMembers(vlanChangeDB{
		"PORT|Ethernet0":               {"lanes": "0"},
		"VLAN|Vlan10":                  {"vlanid": "10"},
		"VLAN|Vlan20":                  {"vlanid": "20"},
		"VLAN|Vlan30":                  {"vlanid": "30"},
		"VLAN_MEMBER|Vlan10|Ethernet0": {"tagging_mode": "tagged"},
		"VLAN_MEMBER|Vlan20|Ethernet0": {"tagging_mode": "untagged"},
		"VLAN_MEMBER|Vlan30|Ethernet0": {"tagging_mode": "tagged"},
	})
	for id, want := range map[uint32]string{10: "already a member of Vlan10 with tagging mode", 30: "already an untagged member of Vlan20"} {
		p := &networkVLANPlan{id: id, members: []swtypes.VLANMember{{InterfaceName: "Ethernet0", TaggingMode: "untagged"}}}
		if err := x.check(p); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Vlan%d: %v", id, err)
		}
	}
}
