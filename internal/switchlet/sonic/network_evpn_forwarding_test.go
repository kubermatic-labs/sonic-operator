// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestEVPNRemoteFDBCorrelation(t *testing.T) {
	r := evpnASICFixture()
	r.db["APPL_DB"] = vlanChangeDB{"VXLAN_FDB_TABLE:Vlan10:02:00:00:00:00:01": {"remote_vtep": "192.0.2.2", "vni": "100", "type": "dynamic"}}
	asic := r.db["ASIC_DB"]
	asic[evpnASICPrefix+"VLAN:oid:0x10"] = map[string]string{"SAI_VLAN_ATTR_VLAN_ID": "10"}
	asic[evpnASICPrefix+`FDB_ENTRY:{"bvid":"oid:0x10","mac":"02:00:00:00:00:01","switch_id":"oid:0x99"}`] = map[string]string{"SAI_FDB_ENTRY_ATTR_BRIDGE_PORT_ID": "oid:0x11", "SAI_FDB_ENTRY_ATTR_ENDPOINT_IP": "192.0.2.2"}
	asic[evpnASICPrefix+"BRIDGE_PORT:oid:0x11"] = map[string]string{"SAI_BRIDGE_PORT_ATTR_TYPE": "SAI_BRIDGE_PORT_TYPE_TUNNEL", "SAI_BRIDGE_PORT_ATTR_TUNNEL_ID": "oid:0x1"}
	asic["VIDTORID"]["oid:0x10"] = "oid:0xa10"
	asic["VIDTORID"]["oid:0x11"] = "oid:0xa11"
	fdb := []string{evpnASICPrefix + `FDB_ENTRY:{"bvid":"oid:0x10","mac":"02:00:00:00:00:01","switch_id":"oid:0x99"}`}
	ok, err := evpnRemoteFDBASIC(t.Context(), r, fdb, "vtep1", "192.0.2.1", 10, 100, "02:00:00:00:00:01", "192.0.2.2")
	if err != nil || !ok {
		t.Fatalf("correlated remote FDB: %v %v", ok, err)
	}
	asic[evpnASICPrefix+"BRIDGE_PORT:oid:0x11"]["SAI_BRIDGE_PORT_ATTR_TUNNEL_ID"] = "oid:0xdead"
	if ok, _ := evpnRemoteFDBASIC(t.Context(), r, fdb, "vtep1", "192.0.2.1", 10, 100, "02:00:00:00:00:01", "192.0.2.2"); ok {
		t.Fatal("unrelated tunnel accepted")
	}
}

// countingQoSRead counts the scans, and passes the first key of each twice,
// as Redis can.
type countingQoSRead struct {
	*qosFakeRead
	scans []string
}

func (r *countingQoSRead) scan(ctx context.Context, db, pattern string, visit func(string) error) error {
	r.scans = append(r.scans, pattern)
	first := ""
	if err := r.qosFakeRead.scan(ctx, db, pattern, func(key string) error {
		if first == "" {
			first = key
		}
		return visit(key)
	}); err != nil || first == "" {
		return err
	}
	return visit(first)
}

// The evidence of a mapping lists a bounded sample of the remote MACs and
// VTEPs and says when that is not all of them. It never fails because the
// fabric is large, and all mappings share one scan per table: each walks the
// whole database (#221).
func TestEVPNForwardingEvidenceIsBounded(t *testing.T) {
	t.Parallel()
	const vlans = 4
	// The key passed twice can count twice, but only beyond the sample.
	counted := func(got any, want int) bool { return got == want || want > evpnSampleRows && got == want+1 }
	for _, tc := range []struct{ macs, vteps int }{{0, 0}, {evpnSampleRows, evpnSampleRows}, {evpnSampleRows + 1, evpnSampleRows + 1}, {4000, 512}} {
		t.Run(fmt.Sprintf("%d MACs, %d VTEPs", tc.macs, tc.vteps), func(t *testing.T) {
			t.Parallel()
			fake := evpnASICFixture()
			asic, appl := fake.db["ASIC_DB"], vlanChangeDB{}
			fake.db["APPL_DB"] = appl
			asic["VIDTORID"]["oid:0x11"] = "oid:0xa11"
			asic[evpnASICPrefix+"BRIDGE_PORT:oid:0x11"] = map[string]string{"SAI_BRIDGE_PORT_ATTR_TYPE": "SAI_BRIDGE_PORT_TYPE_TUNNEL", "SAI_BRIDGE_PORT_ATTR_TUNNEL_ID": "oid:0x1"}
			for v := range vlans {
				vlan, bvid := 10+v, fmt.Sprintf("oid:0x%x", 0x100+v)
				asic["VIDTORID"][bvid] = "oid:0xb"
				asic[evpnASICPrefix+"VLAN:"+bvid] = map[string]string{"SAI_VLAN_ATTR_VLAN_ID": fmt.Sprint(vlan)}
				entry := fmt.Sprintf("oid:0x%x", 0x200+v)
				asic["VIDTORID"][entry] = "oid:0xc"
				asic[evpnASICPrefix+"TUNNEL_MAP_ENTRY:"+entry] = map[string]string{"SAI_TUNNEL_MAP_ENTRY_ATTR_TUNNEL_MAP": "oid:0x4", "SAI_TUNNEL_MAP_ENTRY_ATTR_TUNNEL_MAP_TYPE": "SAI_TUNNEL_MAP_TYPE_VNI_TO_VLAN_ID", "SAI_TUNNEL_MAP_ENTRY_ATTR_VNI_ID_KEY": fmt.Sprint(1000 + vlan), "SAI_TUNNEL_MAP_ENTRY_ATTR_VLAN_ID_VALUE": fmt.Sprint(vlan)}
				for i := range tc.macs {
					// The same MACs in every VLAN; those of the first VLAN
					// are missing in the ASIC.
					mac := fmt.Sprintf("02:00:00:00:%02x:%02x", i/256, i%256)
					appl[fmt.Sprintf("VXLAN_FDB_TABLE:Vlan%d:%s", vlan, mac)] = map[string]string{"remote_vtep": "192.0.2.2", "vni": fmt.Sprint(1000 + vlan)}
					if v > 0 {
						asic[evpnASICPrefix+fmt.Sprintf(`FDB_ENTRY:{"bvid":"%s","mac":"%s","switch_id":"oid:0x99"}`, bvid, strings.ToUpper(mac))] = map[string]string{"SAI_FDB_ENTRY_ATTR_BRIDGE_PORT_ID": "oid:0x11", "SAI_FDB_ENTRY_ATTR_ENDPOINT_IP": "192.0.2.2"}
					}
				}
				for i := range tc.vteps {
					appl[fmt.Sprintf("VXLAN_REMOTE_VNI_TABLE:Vlan%d:10.0.%d.%d", vlan, i/256, i%256)] = map[string]string{"vni": fmt.Sprint(1000 + vlan)}
				}
			}
			read := &countingQoSRead{qosFakeRead: fake}
			cached := &cachedQoSRead{read: read}
			for v := range vlans {
				got, err := evpnForwardingEvidence(t.Context(), cached, "192.0.2.1", evpnMapSpec{Tunnel: "vtep1", VLANID: uint32(10 + v), VNI: uint32(1010 + v)})
				if err != nil {
					t.Fatal(err)
				}
				macs, vteps := got["remoteFDB"].([]map[string]any), got["replication"].([]map[string]any)
				if len(macs) != min(tc.macs, evpnSampleRows) || len(vteps) != min(tc.vteps, evpnSampleRows) ||
					got["remoteFDBTruncated"] != (tc.macs > evpnSampleRows) || got["replicationTruncated"] != (tc.vteps > evpnSampleRows) ||
					!counted(got["remoteFDBCount"], tc.macs) || !counted(got["replicationCount"], tc.vteps) {
					t.Fatalf("Vlan%d: %v", 10+v, got)
				}
				for _, mac := range macs {
					if mac["hardwareCorrelated"] != (v > 0) {
						t.Fatalf("Vlan%d: %v", 10+v, mac)
					}
				}
				if raw, _ := json.Marshal(got); len(raw) > 4096 {
					t.Fatalf("%d bytes of evidence for one mapping", len(raw))
				}
			}
			want := []string{"VXLAN_FDB_TABLE:Vlan*", evpnASICPrefix + "FDB_ENTRY:*", "VXLAN_REMOTE_VNI_TABLE:Vlan*"}
			if tc.macs == 0 {
				want = slices.Delete(want, 1, 2)
			}
			if !reflect.DeepEqual(read.scans, want) {
				t.Fatalf("scans %v, want %v", read.scans, want)
			}
		})
	}
}

// A MAC that ages out between the scan and the read of its row is left out.
// It has no VTEP any more, which is not an error. A read that fails is one.
func TestEVPNForwardingEvidenceOfAChangingFabric(t *testing.T) {
	t.Parallel()
	fake := evpnASICFixture()
	fake.db["APPL_DB"] = vlanChangeDB{"VXLAN_FDB_TABLE:Vlan10:02:00:00:00:00:01": {}}
	ref := evpnMapSpec{Tunnel: "vtep1", VLANID: 10, VNI: 100}
	got, err := evpnForwardingEvidence(t.Context(), &cachedQoSRead{read: fake}, "192.0.2.1", ref)
	if err != nil || len(got["remoteFDB"].([]map[string]any)) != 0 {
		t.Fatalf("%v %v", got, err)
	}
	// Out of time, the state is reported as missing; not when the look
	// itself was cancelled.
	late := &cachedQoSRead{read: fake, evidenceEnd: time.Now()}
	if got, err := evpnForwardingEvidence(t.Context(), late, "192.0.2.1", ref); err != nil || got["remoteStateUnavailable"] == nil || got["remoteFDB"] != nil {
		t.Fatalf("%v %v", got, err)
	}
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	if got, err := evpnForwardingEvidence(cancelled, late, "192.0.2.1", ref); err == nil {
		t.Fatalf("a cancelled look was reported as evidence: %v", got)
	}
	fake.errDB = "APPL_DB"
	if _, err := evpnForwardingEvidence(t.Context(), &cachedQoSRead{read: fake}, "192.0.2.1", ref); err == nil {
		t.Fatal("a failed read was reported as evidence")
	}
}

// The route counts of a peer are diagnostic: a RIB that is too large or
// cannot be read is reported and does not fail an established session. A
// missing session still does.
func TestEVPNPeerWithALargeRIB(t *testing.T) {
	t.Parallel()
	s := evpnPeerSpec{Address: "192.0.2.2", RemoteASN: 65002, LocalAddress: "192.0.2.1", AdminState: "Up"}
	for _, tc := range []struct {
		name, state        string
		received           int
		routes             error
		dumps              int
		verified, reported bool
	}{
		{"small", "Established", 2, nil, 1, true, false},
		{"over the output limit", "Established", 2, errors.New("routing observation exceeds 4 MiB"), 1, true, true},
		{"many prefixes", "Established", 256000, nil, 0, true, true},
		{"no session", "Idle", 0, nil, 0, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dumps := 0
			ctx := evpnTestCommands(t, evpnTestFRR, func(cmd *exec.Cmd) ([]byte, error, bool) {
				switch args := strings.Join(cmd.Args, " "); {
				case strings.Contains(args, "evpn summary"):
					return fmt.Appendf(nil, `{"peers":{"192.0.2.2":{"remoteAs":65002,"state":"%s","pfxRcd":%d}}}`, tc.state, tc.received), nil, true
				case strings.Contains(args, "show bgp neighbors"):
					return []byte(`{"192.0.2.2":{"remoteAs":65002,"hostLocal":"192.0.2.1","bgpState":"Established","neighborCapabilities":{"multiprotocolExtensions":{"l2VpnEvpn":{"advertisedAndReceived":true}}}}}`), nil, true
				case strings.Contains(args, "evpn route"):
					dumps++
					return []byte(`{"65001:100":{"[2]:[0]:[0]:[48]:[02:00:00:00:00:01]":{"paths":[]}}}`), tc.routes, true
				}
				return nil, nil, false
			})
			verified, raw, err := evpnPeerEstablished(ctx, s)
			if err != nil || verified != tc.verified || dumps != tc.dumps || strings.Contains(string(raw), "localEVPNRIBUnavailable") != tc.reported {
				t.Fatalf("verified=%v dumps=%d err=%v %s", verified, dumps, err, raw)
			}
			if tc.verified && !tc.reported && !strings.Contains(string(raw), `"localEVPNRIBType2":1`) {
				t.Fatalf("no route counts: %s", raw)
			}
		})
	}
}
