//go:build integration

// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn"
)

// TestEVPNObservationOfABusyFabric observes every L2VNI a generation may
// carry (maxL2VNIs of the switchlet) on a leaf that sees 512 remote VTEPs and
// 4000 remote MACs in each of its VLANs, next to 20000 routes (#323). Every
// mapping must be verified: remote state says nothing about whether the
// generation is right. The log lines are the measurement, against a local Redis; only
// the 15 s that one look may take fail the test, because the time depends on
// what else the machine does.
func TestEVPNObservationOfABusyFabric(t *testing.T) {
	const vlans, vteps, macs = 64, 512, 4000
	m, db := evpnRedisFixture(t)
	requests := vlanVNIRequests(t, db, 100, vlans)
	ctx, _ := vlanVNICommands(t, m)
	if _, statuses := m.NetworkVLANVNIs(ctx, requests, true); slicesNotNil(statuses) {
		t.Fatalf("apply: %+v", statuses)
	}

	fill := func(name string, rows func(pipe redis.Pipeliner)) {
		t.Helper()
		pipe := m.clientPool[name].Pipeline()
		rows(pipe)
		if _, err := pipe.Exec(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	mac := func(i int) string { return fmt.Sprintf("02:00:00:00:%02x:%02x", i/256, i%256) }
	vtep := func(i int) string { return fmt.Sprintf("10.0.%d.%d", i/256, i%256) }
	frr := strings.Builder{}
	frr.WriteString(evpnTestFRR + " address-family l2vpn evpn\n")
	fill("ASIC_DB", func(pipe redis.Pipeliner) {
		// orchagent keeps one more tunnel, with a bridge port, per VTEP.
		for i := range vteps {
			tunnel, port := fmt.Sprintf("oid:0x%x", 0x10000+i), fmt.Sprintf("oid:0x%x", 0x20000+i)
			pipe.HSet(t.Context(), "VIDTORID", tunnel, "oid:0xa", port, "oid:0xb")
			pipe.HSet(t.Context(), evpnASICPrefix+"TUNNEL:"+tunnel, "SAI_TUNNEL_ATTR_TYPE", "SAI_TUNNEL_TYPE_VXLAN", "SAI_TUNNEL_ATTR_ENCAP_SRC_IP", "192.0.2.1", "SAI_TUNNEL_ATTR_ENCAP_DST_IP", vtep(i), "SAI_TUNNEL_ATTR_UNDERLAY_INTERFACE", "oid:0x2", "SAI_TUNNEL_ATTR_DECAP_MAPPERS", "1:oid:0x4")
			pipe.HSet(t.Context(), evpnASICPrefix+"BRIDGE_PORT:"+port, "SAI_BRIDGE_PORT_ATTR_TYPE", "SAI_BRIDGE_PORT_TYPE_TUNNEL", "SAI_BRIDGE_PORT_ATTR_TUNNEL_ID", tunnel)
		}
	})
	fill("APPL_DB", func(pipe redis.Pipeliner) {
		for i := range 20000 {
			pipe.HSet(t.Context(), fmt.Sprintf("ROUTE_TABLE:10.%d.%d.0/24", i/256, i%256), "nexthop", "192.0.2.2")
		}
	})
	for v := range vlans {
		id := 100 + v
		fmt.Fprintf(&frr, "  vni %d\n   rd 65001:%d\n   route-target both 65001:%d\n  exit-vni\n", 10000+id, id, id)
		bvid, entry := fmt.Sprintf("oid:0x%x", 0x1000+v), fmt.Sprintf("oid:0x%x", 0x2000+v)
		fill("ASIC_DB", func(pipe redis.Pipeliner) {
			pipe.HSet(t.Context(), "VIDTORID", bvid, "oid:0xc", entry, "oid:0xd")
			pipe.HSet(t.Context(), evpnASICPrefix+"VLAN:"+bvid, "SAI_VLAN_ATTR_VLAN_ID", id)
			pipe.HSet(t.Context(), evpnASICPrefix+"TUNNEL_MAP_ENTRY:"+entry, "SAI_TUNNEL_MAP_ENTRY_ATTR_TUNNEL_MAP", "oid:0x4", "SAI_TUNNEL_MAP_ENTRY_ATTR_TUNNEL_MAP_TYPE", "SAI_TUNNEL_MAP_TYPE_VNI_TO_VLAN_ID", "SAI_TUNNEL_MAP_ENTRY_ATTR_VNI_ID_KEY", 10000+id, "SAI_TUNNEL_MAP_ENTRY_ATTR_VLAN_ID_VALUE", id)
			for i := range macs {
				pipe.HSet(t.Context(), evpnASICPrefix+fmt.Sprintf(`FDB_ENTRY:{"bvid":"%s","mac":"%s","switch_id":"oid:0x21"}`, bvid, strings.ToUpper(mac(i))), "SAI_FDB_ENTRY_ATTR_BRIDGE_PORT_ID", fmt.Sprintf("oid:0x%x", 0x20000+i%vteps))
			}
		})
		fill("APPL_DB", func(pipe redis.Pipeliner) {
			for i := range macs {
				pipe.HSet(t.Context(), fmt.Sprintf("VXLAN_FDB_TABLE:Vlan%d:%s", id, mac(i)), "remote_vtep", vtep(i%vteps), "vni", 10000+id, "type", "dynamic")
			}
			for i := range vteps {
				pipe.HSet(t.Context(), fmt.Sprintf("VXLAN_REMOTE_VNI_TABLE:Vlan%d:%s", id, vtep(i)), "vni", 10000+id)
			}
		})
	}
	frr.WriteString(" exit-address-family\n")

	ready := txn.Within(evpnTestCommands(t, frr.String(), func(*exec.Cmd) ([]byte, error, bool) { return nil, nil, false }))
	limit := evpnEvidenceTime
	t.Cleanup(func() { evpnEvidenceTime = limit })
	evpnEvidenceTime = time.Minute
	check := func(name string, look func(context.Context) (observed []string)) {
		t.Helper()
		start := time.Now()
		observed := look(ready)
		took := time.Since(start)
		size := 0
		for i, raw := range observed {
			size += len(raw)
			for _, want := range []string{`"remoteFDBCount":4000`, `"remoteFDBTruncated":true`, `"replicationCount":512`, `"replicationTruncated":true`, `"hardwareCorrelated":true`} {
				if !strings.Contains(raw, want) {
					t.Fatalf("%s, entry %d: no %s in %s", name, i, want, raw)
				}
			}
			if strings.Contains(raw, `"hardwareCorrelated":false`) {
				t.Fatalf("%s, entry %d: a MAC is not correlated: %s", name, i, raw)
			}
		}
		t.Logf("%s of %d VLANs, each with %d remote VTEPs and %d remote MACs: %s, %d bytes of evidence", name, vlans, vteps, macs, took.Round(time.Millisecond), size)
	}
	check("observation of all mappings", func(ctx context.Context) (out []string) {
		results, statuses := m.NetworkVLANVNIs(ctx, requests, false)
		for i, r := range results {
			if statuses[i] != nil || !r.ConfigurationVerified || !r.RuntimeVerified {
				t.Fatalf("entry %d not verified: %+v %+v", i, r, statuses[i])
			}
			out = append(out, string(r.Observed))
		}
		return out
	})
	check("observation of one mapping", func(ctx context.Context) []string {
		r, st := m.GetNetworkResource(ctx, requests[0])
		if st != nil || !r.RuntimeVerified {
			t.Fatalf("not verified: %+v %+v", r, st)
		}
		return []string{string(r.Observed)}
	})

	// Remote state that takes too long to read is left out, and says so.
	evpnEvidenceTime = 50 * time.Millisecond
	start := time.Now()
	results, statuses := m.NetworkVLANVNIs(ready, requests, false)
	t.Logf("observation of all mappings without the remote state: %s", time.Since(start).Round(time.Millisecond))
	for i, r := range results {
		if statuses[i] != nil || !r.RuntimeVerified || !strings.Contains(string(r.Observed), "remoteStateUnavailable") {
			t.Fatalf("entry %d: %+v %+v", i, r, statuses[i])
		}
	}
}
