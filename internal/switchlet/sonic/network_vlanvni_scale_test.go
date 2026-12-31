// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"reflect"
	"testing"

	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
)

// The rows of a VLANVNI entry depend on its request alone: the ownership
// check of a generation with hundreds of them reads neither the journal nor
// CONFIG_DB (#221), and it still sees every row and field the write path
// plans.
func TestNetworkPlannedKeysOfAVLANVNIReadNothing(t *testing.T) {
	t.Parallel()
	r := &swtypes.NetworkRequest{Kind: networkKindVLANVNI, OwnerID: "uid", Spec: []byte(`{"tunnel":"vtep1","vlanID":100,"vni":10100,"routeDistinguisher":"65001:100","importRouteTargets":["65001:100","65001:7"],"exportRouteTargets":["65001:100"]}`)}
	got, err := (&SonicBackend{}).NetworkPlannedKeys(t.Context(), r)
	want := map[string][]string{
		"VXLAN_TUNNEL_MAP|vtep1|map_10100_Vlan100":                       {"vlan", "vni"},
		"BGP_GLOBALS_EVPN_VNI|default|" + evpnAF + "|10100":              {"route-distinguisher"},
		"BGP_GLOBALS_EVPN_VNI_RT|default|" + evpnAF + "|10100|65001:100": {"route-target-type"},
		"BGP_GLOBALS_EVPN_VNI_RT|default|" + evpnAF + "|10100|65001:7":   {"route-target-type"},
	}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v %v, want %v", got, err, want)
	}
	r.Spec = []byte(`{"tunnel":"vtep1","vlanID":0,"vni":10100,"routeDistinguisher":"65001:100"}`)
	if _, err := (&SonicBackend{}).NetworkPlannedKeys(t.Context(), r); err == nil {
		t.Fatal("an invalid request was planned")
	}
}
