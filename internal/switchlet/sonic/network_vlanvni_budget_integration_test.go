//go:build integration

// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn"
	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
)

// vlanVNIBudgetEntries is the number of VLANVNI entries measured: a Subnet
// produces one next to each VLAN, and a switch may carry a few hundred.
const vlanVNIBudgetEntries = 200

// vlanVNICommandsPerEntry is the number of container commands per VLANVNI
// entry (apply and verify) that the manager's limit of EVPN entries per
// generation (switchConfigMaxEVPNEntries) assumes.
const vlanVNICommandsPerEntry = 16

// TestNetworkVLANVNIManyEntriesBudget measures how long a generation of many
// VLANVNI entries takes to apply and verify one at a time (#142), against
// a local Redis, and counts the container commands each entry runs. On a
// switch every container command (docker exec into bgp or swss) costs
// another 0.1 to 0.5 s, which this machine does not show; the log line is
// the measurement the limit of entries per generation rests on.
func TestNetworkVLANVNIManyEntriesBudget(t *testing.T) {
	m, db := evpnRedisFixture(t)
	pipe := db.Pipeline()
	var reqs []*swtypes.NetworkRequest
	for i := range vlanVNIBudgetEntries {
		id := 100 + i
		pipe.HSet(t.Context(), fmt.Sprintf("VLAN|Vlan%d", id), "vlanid", fmt.Sprint(id))
		spec := fmt.Sprintf(`{"tunnel":"vtep1","vlanID":%d,"vni":%d,"routeDistinguisher":"65001:%d","importRouteTargets":["65001:%d"],"exportRouteTargets":["65001:%d"]}`, id, 10000+id, id, id, id)
		r := evpnTestRequest("VLANVNI", spec)
		r.OwnerID = fmt.Sprintf("vni-%d", id)
		reqs = append(reqs, r)
	}
	if _, err := pipe.Exec(t.Context()); err != nil {
		t.Fatal(err)
	}
	var commands atomic.Int64
	ctx := evpnTestCommands(t, evpnTestFRR, func(*exec.Cmd) ([]byte, error, bool) {
		commands.Add(1)
		return nil, nil, false
	})
	routing := ctx.Value(routingCommandRunnerKey{}).(routingCommandRunner)
	ctx = context.WithValue(ctx, routingCommandRunnerKey{}, routingCommandRunner(func(cmd *exec.Cmd) ([]byte, error) {
		commands.Add(1)
		return routing(cmd)
	}))
	ctx = txn.Within(ctx)
	m.txnPreflightWait = networkPreflightWait

	start := time.Now()
	for _, r := range reqs {
		if _, st := m.EnsureNetworkResource(ctx, r); st != nil {
			t.Fatalf("%s: %+v", r.OwnerID, st)
		}
	}
	applied, applyCommands := time.Since(start), commands.Load()
	start = time.Now()
	for _, r := range reqs {
		out, _ := m.GetNetworkResource(ctx, r)
		if out == nil || !out.ConfigurationVerified {
			t.Fatalf("%s not verified: %+v", r.OwnerID, out)
		}
	}
	verified, verifyCommands := time.Since(start), commands.Load()-applyCommands
	perEntry := float64(applyCommands+verifyCommands) / vlanVNIBudgetEntries
	t.Logf("%d VLANVNI entries one at a time: apply %s, verify %s, %.1f container commands per entry (apply %d, verify %d)",
		vlanVNIBudgetEntries, applied.Round(time.Millisecond), verified.Round(time.Millisecond), perEntry, applyCommands, verifyCommands)
	if perEntry > vlanVNICommandsPerEntry {
		t.Fatalf("%.1f container commands per VLANVNI entry; the manager's limit of EVPN entries per generation assumes at most %d", perEntry, vlanVNICommandsPerEntry)
	}
}

// TestNetworkVLANVNIDeliveryLimitBudget measures the largest run of VLANVNI entries
// the manager sends in one delivery (switchConfigMaxVLANVNIEntries), as the
// last of a switch with 1024 mappings, 3000 more CONFIG_DB rows and 20000
// routes: the ownership check, the write and the observation (#221). The
// manager's limit rests on it, with a switch CPU assumed four times slower,
// so the three together must take less than a quarter of the 45 s a
// transaction has. Neither the time a container command takes on a switch nor
// that of FRR and orchagent shows here.
func TestNetworkVLANVNIDeliveryLimitBudget(t *testing.T) {
	const batch, total, budget = 256, 1024, 45 * time.Second / 4
	m, db := evpnRedisFixture(t)
	requests := vlanVNIRequests(t, db, 100, total)
	ctx, commands := vlanVNICommands(t, m)
	pipe := db.Pipeline()
	for i := range 3000 {
		pipe.HSet(t.Context(), fmt.Sprintf("VLAN_MEMBER|Vlan%d|Ethernet%d", 1+i%90, i), "tagging_mode", "tagged")
	}
	if _, err := pipe.Exec(t.Context()); err != nil {
		t.Fatal(err)
	}
	var applied time.Duration
	var applyCommands int64
	for i := 0; i < total; i += batch {
		start, before := time.Now(), commands.Load()
		if _, statuses := m.NetworkVLANVNIs(ctx, requests[i:i+batch], true); slicesNotNil(statuses) {
			t.Fatalf("batch at %d: %+v", i, statuses)
		}
		applied, applyCommands = time.Since(start), commands.Load()-before
	}
	last := requests[total-batch:]
	start := time.Now()
	for _, r := range last {
		if _, err := m.NetworkPlannedKeys(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	checked := time.Since(start)

	// FRR and the ASIC took every mapping over.
	frr := strings.Builder{}
	frr.WriteString(evpnTestFRR + " address-family l2vpn evpn\n")
	pipe = m.clientPool["ASIC_DB"].Pipeline()
	for i := range total {
		id := 100 + i
		fmt.Fprintf(&frr, "  vni %d\n   rd 65001:%d\n   route-target both 65001:%d\n  exit-vni\n", 10000+id, id, id)
		oid := fmt.Sprintf("oid:0x%x", 0x1000+i)
		pipe.HSet(t.Context(), "VIDTORID", oid, fmt.Sprintf("oid:0x%x", 0x100000+i))
		pipe.HSet(t.Context(), evpnASICPrefix+"TUNNEL_MAP_ENTRY:"+oid, map[string]string{"SAI_TUNNEL_MAP_ENTRY_ATTR_TUNNEL_MAP": "oid:0x4", "SAI_TUNNEL_MAP_ENTRY_ATTR_TUNNEL_MAP_TYPE": "SAI_TUNNEL_MAP_TYPE_VNI_TO_VLAN_ID", "SAI_TUNNEL_MAP_ENTRY_ATTR_VNI_ID_KEY": fmt.Sprint(10000 + id), "SAI_TUNNEL_MAP_ENTRY_ATTR_VLAN_ID_VALUE": fmt.Sprint(id)})
	}
	frr.WriteString(" exit-address-family\n")
	if _, err := pipe.Exec(t.Context()); err != nil {
		t.Fatal(err)
	}
	pipe = m.clientPool["APPL_DB"].Pipeline()
	for i := range 20000 {
		pipe.HSet(t.Context(), fmt.Sprintf("ROUTE_TABLE:10.%d.%d.0/24", i/256, i%256), "nexthop", "192.0.2.2")
	}
	if _, err := pipe.Exec(t.Context()); err != nil {
		t.Fatal(err)
	}
	ready := txn.Within(evpnTestCommands(t, frr.String(), func(*exec.Cmd) ([]byte, error, bool) { return nil, nil, false }))
	start = time.Now()
	results, _ := m.NetworkVLANVNIs(ready, last, false)
	observed := time.Since(start)
	for i, r := range results {
		if r == nil || !r.ConfigurationVerified || !r.RuntimeVerified {
			t.Fatalf("entry %d not verified: %+v", i, r)
		}
	}
	t.Logf("%d of %d VLANVNI entries: ownership check %s, apply %s with %d container commands, observe %s", batch, total, checked.Round(time.Millisecond), applied.Round(time.Millisecond), applyCommands, observed.Round(time.Millisecond))
	if applyCommands > 8 {
		t.Fatalf("%d container commands for one run; the manager's limit assumes at most 8", applyCommands)
	}
	if sum := checked + applied + observed; sum > budget {
		t.Fatalf("%s for one run; the manager's limit assumes at most %s", sum, budget)
	}
}
