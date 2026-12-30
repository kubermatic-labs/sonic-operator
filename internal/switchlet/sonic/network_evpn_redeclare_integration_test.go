//go:build integration

// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/redis/go-redis/v9"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn/txntest"
	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
)

const (
	mappingsPeer   = "BGP_NEIGHBOR|default|192.0.2.2"
	mappingsPeerAF = "BGP_NEIGHBOR_AF|default|192.0.2.2|l2vpn_evpn"
	mappingsSecond = "VXLAN_TUNNEL_MAP|vtep1|map_200_Vlan20"
)

// mappingsEntries is a leaf with the tenants' L2VNIs: VNI 100 on VLAN 10 and,
// with second, VNI 200 on VLAN 20. Its peers are in state.
func mappingsEntries(t *testing.T, state string, second bool) []*swtypes.NetworkRequest {
	return firstBootEntries(t, state, func(s *api.SwitchConfigSpec) {
		if !second {
			return
		}
		rt := api.RouteIdentifier("65001:200")
		s.VLANs = append(s.VLANs, api.SwitchConfigVLAN{ID: 20, L2VNI: &api.SwitchConfigL2VNI{VNI: 200, RouteDistinguisher: rt, ImportRouteTargets: []api.RouteIdentifier{rt}, ExportRouteTargets: []api.RouteIdentifier{rt}, Advertise: true}})
		p := &s.EVPNPeers[0]
		p.ImportRouteTargets = append(slices.Clone(p.ImportRouteTargets), rt)
		p.ExportRouteTargets = append(slices.Clone(p.ExportRouteTargets), rt)
	})
}

func vlanVNIClaims(entries []*swtypes.NetworkRequest) map[string]bool {
	out := map[string]bool{}
	for _, r := range entries {
		if r.Kind == networkKindVLANVNI {
			out[r.OwnerID] = true
		}
	}
	return out
}

// applyMappings applies a generation as the server package does
// (switchConfigPlan): the peers, the dropped L2VNIs, the entries. It stops
// before step number stop, if that is positive.
func applyMappings(ctx context.Context, m *SonicBackend, before, after []*swtypes.NetworkRequest, stop int) error {
	if stop == 1 {
		return errStop
	}
	if err := m.PrepareEVPNMappings(ctx, after); err != nil {
		return err
	}
	if stop == 2 {
		return errStop
	}
	keep := vlanVNIClaims(after)
	for owner := range vlanVNIClaims(before) {
		if !keep[owner] {
			if err := m.DeleteNetworkClaim(ctx, networkKindVLANVNI, owner); err != nil {
				return err
			}
		}
	}
	return applyStaged(ctx, m, after, stop-2)
}

type mappingsFixture struct {
	*kindTransaction
	frr     *simulatedFRR
	ctx     context.Context
	applied []*swtypes.NetworkRequest
	number  int64
}

func newMappingsFixture(t *testing.T) *mappingsFixture {
	t.Helper()
	k, frr := firstBootFixture(t)
	if err := k.m.clientPool["CONFIG_DB"].HSet(t.Context(), "VLAN|Vlan20", "vlanid", "20").Err(); err != nil {
		t.Fatal(err)
	}
	asic := k.m.clientPool["ASIC_DB"]
	entry := asic.HGetAll(t.Context(), evpnASICPrefix+"TUNNEL_MAP_ENTRY:oid:0x5").Val()
	entry["SAI_TUNNEL_MAP_ENTRY_ATTR_VNI_ID_KEY"], entry["SAI_TUNNEL_MAP_ENTRY_ATTR_VLAN_ID_VALUE"] = "200", "20"
	if err := asic.HSet(t.Context(), evpnASICPrefix+"TUNNEL_MAP_ENTRY:oid:0x15", entry).Err(); err != nil {
		t.Fatal(err)
	}
	if err := asic.HSet(t.Context(), "VIDTORID", "oid:0x15", "oid:0xb5").Err(); err != nil {
		t.Fatal(err)
	}
	return &mappingsFixture{kindTransaction: k, frr: frr, ctx: frr.context(t.Context())}
}

// deliver applies a generation and confirms it, and nothing is saved before.
func (f *mappingsFixture) deliver(t *testing.T, entries []*swtypes.NetworkRequest, stop int) txn.Report {
	t.Helper()
	f.number++
	saves := *f.saves
	var r txn.Report
	for _, connection := range []string{"a", "b"} {
		var err error
		r, err = f.engine.Apply(f.ctx, f.plan(f.number, func(ctx context.Context) error { return applyMappings(ctx, f.m, f.applied, entries, stop) }), fmt.Sprint(f.number, connection))
		if err != nil {
			t.Fatal(err)
		}
		if r.Outcome != txn.OutcomeAwaitingConfirmation {
			break
		}
		if *f.saves != saves {
			t.Fatal("saved before the confirmation")
		}
	}
	if r.Outcome == txn.OutcomeApplied {
		f.applied = entries
	}
	return r
}

func (f *mappingsFixture) apply(t *testing.T, state string, second bool) {
	t.Helper()
	if r := f.deliver(t, mappingsEntries(t, state, second), -1); r.Outcome != txn.OutcomeApplied {
		t.Fatalf("peers %s, second L2VNI %v: %+v", state, second, r)
	}
}

func (f *mappingsFixture) journal(t *testing.T) *networkJournalState {
	t.Helper()
	j, err := f.m.lockNetworkJournal(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer j.close()
	state, err := loadNetworkJournal(j)
	if err != nil {
		t.Fatal(err)
	}
	return state
}

// watchSessions fails the test if a row of an L2VNI, or the route targets of
// the peer, change while FRR may still run the session.
func (f *mappingsFixture) watchSessions(t *testing.T) {
	overlay := func(db vlanChangeDB) vlanChangeDB {
		out := vlanChangeDB{}
		for key, row := range db {
			if strings.HasPrefix(key, "VXLAN_TUNNEL_MAP|") || strings.HasPrefix(key, "BGP_GLOBALS_EVPN_") || strings.HasPrefix(key, evpnCommunityListRows) {
				out[key] = row
			}
		}
		return out
	}
	last := f.config(t)
	f.frr.onRead = func(db vlanChangeDB) {
		if last[mappingsPeer][bgpAdminStatus] == bgpAdminUp && !reflect.DeepEqual(overlay(last), overlay(db)) {
			t.Error("the overlay changed under an enabled session")
		}
		last = db
	}
}

// L2VNIs are added to and removed from an applied advertisement: in a
// generation that shuts the peers down itself, or while they are down already,
// also together with enabling them again.
func TestEVPNMappingsChange(t *testing.T) {
	f := newMappingsFixture(t)
	f.apply(t, "Up", false)
	f.watchSessions(t)
	one := f.config(t)
	f.apply(t, "Down", true)
	db := f.config(t)
	if db[mappingsSecond] == nil || db[mappingsPeer][bgpAdminStatus] != bgpAdminDown {
		t.Fatalf("the L2VNI was not added: %v", db)
	}
	f.apply(t, "Up", true)
	both := f.config(t)
	if both[mappingsPeer][bgpAdminStatus] != bgpAdminUp || both[mappingsPeerAF][bgpAdminStatus] != bgpAdminUp {
		t.Fatal("the peers are not enabled again")
	}
	f.apply(t, "Down", false)
	f.apply(t, "Up", false)
	if db := f.config(t); !reflect.DeepEqual(one, db) {
		t.Fatalf("something of the removed L2VNI is left:\n%v\n%v", one, db)
	}
	// Peers that are down already: change and enable in one generation.
	f.apply(t, "Down", false)
	f.apply(t, "Up", true)
	if db := f.config(t); !reflect.DeepEqual(both, db) {
		t.Fatalf("not the same configuration:\n%v\n%v", both, db)
	}
	if refs := f.journal(t).Records[evpnRecordIdentity].EVPNMappings; len(refs) != 2 {
		t.Fatalf("recorded mappings: %+v", refs)
	}
}

// Wherever the change fails, all of it is rolled back, and the sessions that
// ran before are enabled again.
func TestEVPNMappingsChangeRollsBackAtEveryStep(t *testing.T) {
	for _, tc := range []struct {
		name          string
		before        string
		second, after bool
		state         string
	}{
		{"add", "Up", false, true, "Down"},
		{"remove", "Up", true, false, "Down"},
		{"remove and enable", "Down", true, false, "Up"},
	} {
		entries := mappingsEntries(t, tc.state, tc.after)
		last := len(entries) + 3
		if tc.state == "Up" {
			last += 2 // both peers are written twice
		}
		for stop := 1; stop <= last; stop++ {
			t.Run(fmt.Sprintf("%s, step %d", tc.name, stop), func(t *testing.T) {
				t.Parallel()
				f := newMappingsFixture(t)
				f.frr.lag = 0
				f.apply(t, "Up", tc.second)
				if tc.before == "Down" {
					f.apply(t, "Down", tc.second)
				}
				before, journal, saves := f.config(t), f.journal(t), *f.saves
				f.number++
				r, err := f.engine.Apply(f.ctx, f.plan(f.number, func(ctx context.Context) error {
					if err := applyMappings(ctx, f.m, f.applied, entries, stop); err != nil {
						return err
					}
					return errStop // every step was made
				}), "c")
				if err != nil || r.Outcome != txn.OutcomeRolledBack || !strings.Contains(r.Reason, errStop.Error()) {
					t.Fatalf("%+v %v", r, err)
				}
				if after := f.config(t); !reflect.DeepEqual(before, after) || !reflect.DeepEqual(journal.Records, f.journal(t).Records) {
					t.Fatalf("not rolled back:\n%v\n%v", before, after)
				}
				if *f.saves != saves {
					t.Fatal("an unconfirmed generation was saved")
				}
			})
		}
	}
}

// With a peer that stays up nothing is written, and its session goes on.
func TestEVPNMappingsKeepRunningSession(t *testing.T) {
	for _, second := range []bool{false, true} {
		f := newMappingsFixture(t)
		f.apply(t, "Up", second)
		_, before, err := f.m.vlanChangeSnapshot(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		r := f.deliver(t, mappingsEntries(t, "Up", !second), -1)
		if r.Outcome != txn.OutcomeRolledBack || !strings.Contains(r.Reason, "Set adminState Down on every SwitchEVPNPeer and SwitchBGPPeer") || !strings.Contains(r.Reason, mappingsPeer) {
			t.Fatalf("%+v", r)
		}
		if _, after, err := f.m.vlanChangeSnapshot(t.Context()); err != nil || after != before || f.frr.stopped {
			t.Fatalf("the switch was changed: %v", err)
		}
		// The entry refuses it on its own, too.
		for _, r := range mappingsEntries(t, "Up", !second) {
			if r.Kind == "EVPN" {
				if _, st := f.m.EnsureNetworkResource(f.ctx, r); st == nil || !strings.Contains(st.Message, evpnPeersDownFirst) {
					t.Fatalf("%v", st)
				}
			}
		}
	}
}

// A session that FRR runs although CONFIG_DB has it shut down stops the change.
func TestEVPNMappingsNeedFRRShutdown(t *testing.T) {
	f := newMappingsFixture(t)
	f.apply(t, "Up", false)
	f.apply(t, "Down", false)
	before := f.config(t)
	native := f.ctx.Value(routingCommandRunnerKey{}).(routingCommandRunner)
	ctx := context.WithValue(f.ctx, routingCommandRunnerKey{}, routingCommandRunner(func(cmd *exec.Cmd) ([]byte, error) {
		out, err := native(cmd)
		return []byte(strings.Replace(string(out), " neighbor 192.0.2.2 shutdown\n", "", 1)), err
	}))
	for _, r := range mappingsEntries(t, "Down", true) {
		if r.Kind == "EVPN" {
			if _, st := f.m.EnsureNetworkResource(ctx, r); st == nil || !strings.Contains(st.Message, "shutdown") {
				t.Fatalf("%v", st)
			}
		}
	}
	if !reflect.DeepEqual(before, f.config(t)) || len(f.journal(t).Records[evpnRecordIdentity].EVPNMappings) != 1 {
		t.Fatal("the mappings were replaced")
	}
}

// L2VNIs that somebody else made are not touched, and the change is refused
// before the sessions are shut down.
func TestEVPNMappingsForeign(t *testing.T) {
	foreign := vlanChangeDB{
		"VXLAN_TUNNEL_MAP|vtep1|map_300_Vlan30":            {"vlan": "Vlan30", "vni": "300"},
		"BGP_GLOBALS_EVPN_VNI|default|l2vpn_evpn|300":      {"route-distinguisher": "65001:300"},
		"BGP_GLOBALS_EVPN_VNI_RT|default|l2vpn_evpn|300|9": {"route-target-type": "both"},
	}
	write := func(t *testing.T, f *mappingsFixture, rows vlanChangeDB) {
		t.Helper()
		for key, row := range rows {
			if err := f.m.clientPool["CONFIG_DB"].HSet(t.Context(), key, row).Err(); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, key := range slices.Sorted(maps.Keys(foreign)) {
		for _, second := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, remove %v", key, second), func(t *testing.T) {
				f := newMappingsFixture(t)
				f.apply(t, "Up", second)
				write(t, f, vlanChangeDB{key: foreign[key]})
				before := f.config(t)
				r := f.deliver(t, mappingsEntries(t, "Down", !second), -1)
				if r.Outcome != txn.OutcomeRolledBack || !strings.Contains(r.Reason, key) || !strings.Contains(r.Reason, "did not create it") {
					t.Fatalf("%+v", r)
				}
				if !reflect.DeepEqual(before, f.config(t)) || f.frr.stopped {
					t.Fatal("the switch was changed")
				}
			})
		}
	}
	t.Run("adopted", func(t *testing.T) {
		f := newMappingsFixture(t)
		f.apply(t, "Up", true)
		// As if the row had been there when its L2VNI was applied first.
		j, err := f.m.lockNetworkJournal(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		state, err := loadNetworkJournal(j)
		if err != nil {
			t.Fatal(err)
		}
		delete(evpnMappingRecord(state, mappingsSecond).Owned, mappingsSecond)
		err = storeNetworkJournal(j, state)
		j.close()
		if err != nil {
			t.Fatal(err)
		}
		before := f.config(t)
		r := f.deliver(t, mappingsEntries(t, "Down", false), -1)
		if r.Outcome != txn.OutcomeRolledBack || !strings.Contains(r.Reason, mappingsSecond+" was on the switch before") {
			t.Fatalf("%+v", r)
		}
		if !reflect.DeepEqual(before, f.config(t)) || f.frr.stopped {
			t.Fatal("the switch was changed")
		}
	})
}

// A changed set passes the suite of the table groups: it is rolled back after
// a crash or a failed operation at any point.
func TestEVPNMappingsChangeSuite(t *testing.T) {
	for _, second := range []bool{false, true} {
		t.Run(fmt.Sprintf("remove %v", second), func(t *testing.T) {
			f := newMappingsFixture(t)
			f.apply(t, "Up", second)
			seed := f.config(t)
			journal, err := os.ReadFile(filepath.Join(f.m.networkJournalDir, "network.json"))
			if err != nil {
				t.Fatal(err)
			}
			entries := mappingsEntries(t, "Down", !second)
			db := newVLANRedis(t)
			txntest.TestGroup(t, func(t *testing.T) *txntest.Switch {
				b, sw := newSuiteSwitch(t, db, seed)
				if err := os.WriteFile(filepath.Join(b.dir, "network.json"), journal, 0o600); err != nil {
					t.Fatal(err)
				}
				// FRR reads CONFIG_DB past the failing operations.
				frr := &simulatedFRR{t: t, m: &SonicBackend{clientPool: map[string]*redis.Client{"CONFIG_DB": db}}, ups: map[string]bool{}}
				var m *SonicBackend
				sw.Open = func(t *testing.T) txn.Group {
					m = b.backend(t)
					for _, name := range []string{"APPL_DB", "ASIC_DB", "COUNTERS_DB"} {
						m.clientPool[name] = f.m.clientPool[name]
					}
					g, err := m.NetworkTransactionGroup()
					if err != nil {
						t.Fatal(err)
					}
					return g
				}
				sw.Steps = []func(context.Context) error{
					func(ctx context.Context) error { return m.PrepareEVPNMappings(frr.context(ctx), entries) },
					func(ctx context.Context) error {
						m.txnPreflightWait = 0 // FRR follows at once
						return applyMappings(frr.context(ctx), m, f.applied, entries, -1)
					},
				}
				sw.Foreign = func(t *testing.T) {
					for key, field := range map[string]string{mappingsPeer: "name", "FOREIGN|x": "a"} {
						if err := db.HSet(t.Context(), key, field, "foreign").Err(); err != nil {
							t.Fatal(err)
						}
					}
				}
				return sw
			})
		})
	}
}
