// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package sonic

import (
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
