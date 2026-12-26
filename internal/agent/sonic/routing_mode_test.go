// SPDX-License-Identifier: Apache-2.0

package sonic

import "testing"

func TestRoutingMode(t *testing.T) {
	const framework, mode = "frr_mgmt_framework_config", "docker_routing_config_mode"
	for _, tc := range []struct {
		name string
		meta map[string]string
		want string
	}{
		{"defaults", map[string]string{"hostname": "leaf1"}, "Traditional"},
		{"separated", map[string]string{framework: "false", mode: "separated"}, "Traditional"},
		{"unified", map[string]string{framework: "true", mode: "unified"}, "Unified"},
		{"framework only", map[string]string{framework: "true"}, ""},
		{"mode only", map[string]string{mode: "unified"}, ""},
		{"split", map[string]string{mode: "split"}, ""},
	} {
		if got := routingMode(tc.meta); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}
