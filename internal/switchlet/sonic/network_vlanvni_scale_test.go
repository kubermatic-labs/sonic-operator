// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
)

// countingQoSRead counts the key scans. full fails the scan of a whole table,
// as one with more keys than a read may return does.
type countingQoSRead struct {
	*qosFakeRead
	scans []string
	full  bool
}

func (r *countingQoSRead) keys(ctx context.Context, db, pattern string) ([]string, error) {
	r.scans = append(r.scans, pattern)
	if r.full && strings.Count(pattern, ":") == 1 {
		return nil, errors.New("scan exceeds limit")
	}
	return r.qosFakeRead.keys(ctx, db, pattern)
}

// Every key scan walks the whole APPL_DB, so the keys of many mappings come
// from one scan per table (#221). A table too large for that is read per
// mapping as before.
func TestCachedQoSReadListsATableOnce(t *testing.T) {
	t.Parallel()
	appl := vlanChangeDB{"VXLAN_FDB_TABLE:Vlan1000:00:11:22:33:44:55": {"vni": "1000"}}
	for i := range 50 {
		appl[fmt.Sprintf("VXLAN_FDB_TABLE:Vlan%d:00:11:22:33:44:55", 100+i)] = map[string]string{"vni": fmt.Sprint(i)}
	}
	for _, full := range []bool{false, true} {
		read := &countingQoSRead{qosFakeRead: &qosFakeRead{db: map[string]vlanChangeDB{"APPL_DB": appl}}, full: full}
		cached := &cachedQoSRead{read: read}
		for i := range 50 {
			prefix := fmt.Sprintf("VXLAN_FDB_TABLE:Vlan%d:", 100+i)
			keys, err := cached.keys(t.Context(), "APPL_DB", prefix+"*")
			if err != nil || !reflect.DeepEqual(keys, []string{prefix + "00:11:22:33:44:55"}) {
				t.Fatalf("full=%v %s: %v %v", full, prefix, keys, err)
			}
		}
		if want := map[bool]int{false: 1, true: 51}[full]; len(read.scans) != want {
			t.Fatalf("full=%v: %d scans, want %d: %v", full, len(read.scans), want, read.scans)
		}
	}
}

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
