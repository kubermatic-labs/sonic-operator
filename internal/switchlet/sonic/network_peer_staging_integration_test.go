//go:build integration

// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os/exec"
	"reflect"
	"slices"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/peerstaging"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn"
	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
)

// simulatedFRR stands in for frrcfgd and FRR: its running configuration is
// what CONFIG_DB says, taken over a few reads late.
type simulatedFRR struct {
	t *testing.T
	m *SonicBackend
	// lag is how many reads still show the previous configuration after
	// CONFIG_DB changed.
	lag, behind   int
	applied, seen vlanChangeDB
	// peers is how many peers, from 192.0.2.2 on, the kernel has a route to.
	peers int
	// commands counts the container commands.
	commands int
	// ups are the peers that were enabled at any time, and stopped tells
	// that a peer was seen shut down again with its policy still there.
	ups     map[string]bool
	stopped bool
	// noBFDD tells that bfdd does not run, and bfd is what FRR prints for the
	// BFD sessions, "" for none.
	noBFDD bool
	bfd    string
	// onRead, if set, sees CONFIG_DB at every read.
	onRead func(vlanChangeDB)
}

func (f *simulatedFRR) read() vlanChangeDB {
	db, _, err := f.m.vlanChangeSnapshot(context.Background())
	if err != nil {
		f.t.Fatal(err)
	}
	if missing := enabledPeersWithoutPolicy(db); len(missing) > 0 {
		f.t.Errorf("enabled without a complete policy: %v", missing)
	}
	for key, row := range db {
		if !strings.HasPrefix(key, bgpNeighborTable) {
			continue
		}
		if row[bgpAdminStatus] == bgpAdminUp {
			f.ups[key] = true
		} else if f.ups[key] {
			f.stopped = true
		}
	}
	if f.onRead != nil {
		f.onRead(db)
	}
	if !reflect.DeepEqual(db, f.seen) {
		f.seen, f.behind = db, f.lag
	}
	if f.behind > 0 {
		f.behind--
	} else {
		f.applied = db
	}
	return f.applied
}

func (f *simulatedFRR) context(ctx context.Context) context.Context {
	native := evpnTestCommands(f.t, "", nil).Value(evpnCommandRunnerKey{}).(evpnCommandRunner)
	ctx = withKernel(ctx, evpnTestKernel(f.t, func(k *fakeKernel) {
		for n := 1; n < f.peers; n++ {
			a := fmt.Sprintf("192.0.2.%d", 2+n)
			k.routes[a+" from 192.0.2.1"] = kernelRouteFixture(a, 2)
		}
	}))
	ctx = context.WithValue(ctx, evpnCommandRunnerKey{}, evpnCommandRunner(func(cmd *exec.Cmd) ([]byte, error) {
		f.commands++
		if strings.Contains(strings.Join(cmd.Args, " "), "show bgp l2vpn evpn summary json") {
			return []byte(`{}`), nil
		}
		return native(cmd)
	}))
	return context.WithValue(ctx, routingCommandRunnerKey{}, routingCommandRunner(func(cmd *exec.Cmd) ([]byte, error) {
		f.commands++
		switch args := strings.Join(cmd.Args[1:], " "); args {
		case "exec bgp supervisorctl status":
			if f.noBFDD {
				return []byte("frrcfgd RUNNING\nbgpd RUNNING\nzebra RUNNING\nbfdd STOPPED"), nil
			}
			return []byte("frrcfgd RUNNING\nbgpd RUNNING\nzebra RUNNING\nbfdd RUNNING"), nil
		case "exec bgp vtysh -c show bfd peers json":
			if f.bfd == "" {
				return []byte("[]"), nil
			}
			return []byte(f.bfd), nil
		case "exec bgp vtysh -c show running-config":
			return []byte(renderFRR(f.read())), nil
		case "exec bgp vtysh -c show bgp vrf all summary json":
			return []byte(`{}`), nil
		default:
			return nil, fmt.Errorf("unexpected command %s", args)
		}
	}))
}

// renderFRR is FRR's running configuration for the default VRF of db, as
// frrcfgd renders it. The per-VNI lines need advertise-all-vni, as in FRR
// 10.4.1.
func renderFRR(db vlanChangeDB) string {
	global := db["BGP_GLOBALS|default"]
	if global == nil {
		return "frr defaults traditional\n"
	}
	keys := slices.Sorted(maps.Keys(db))
	parts := func(key, prefix string) []string {
		rest, ok := strings.CutPrefix(key, prefix)
		if !ok {
			return nil
		}
		return strings.Split(rest, "|")
	}
	var out strings.Builder
	line := func(format string, a ...any) { fmt.Fprintf(&out, format+"\n", a...) }
	line("frr defaults traditional\nrouter bgp %s\n bgp router-id %s\n no bgp default ipv4-unicast", global["local_asn"], global["router_id"])
	if k, h := global["keepalive"], global["holdtime"]; k != "" && h != "" && k+" "+h != "60 180" {
		line(" timers bgp %s %s", k, h)
	}
	for _, key := range keys {
		if p := parts(key, "BGP_NEIGHBOR|default|"); p != nil {
			line(" neighbor %s remote-as %s", p[0], db[key]["asn"])
			if a := db[key]["local_addr"]; a != "" {
				line(" neighbor %s update-source %s", p[0], a)
			}
			if db[key]["admin_status"] == "down" {
				line(" neighbor %s shutdown", p[0])
			}
			// frrcfgd ignores one of the two without the other.
			if k, h := db[key]["keepalive"], db[key]["holdtime"]; k != "" && h != "" {
				line(" neighbor %s timers %s %s", p[0], k, h)
			}
			if db[key]["bfd"] == "true" {
				line(" neighbor %s bfd", p[0])
			}
		}
	}
	for _, af := range []string{"ipv4_unicast", "ipv6_unicast"} {
		line(" address-family %s", strings.ReplaceAll(af, "_", " "))
		for _, key := range keys {
			if p := parts(key, "BGP_GLOBALS_AF_NETWORK|default|"+af+"|"); p != nil {
				line("  network %s", p[0])
			}
			p := parts(key, "BGP_NEIGHBOR_AF|default|")
			if len(p) != 2 || p[1] != af || db[key]["admin_status"] != "up" {
				continue
			}
			line("  neighbor %s activate\n  neighbor %s maximum-prefix %s 100\n  neighbor %s prefix-list %s out", p[0], p[0], db[key]["max_prefix_limit"], p[0], db[key]["prefix_list_out"])
			if in := db[key]["prefix_list_in"]; in != "" {
				line("  neighbor %s prefix-list %s in", p[0], in)
			}
		}
		line(" exit-address-family")
	}
	all := db[evpnGlobalKey]["advertise-all-vni"] == "true"
	unicast := out.String()
	out.Reset()
	for _, key := range keys {
		p := parts(key, "BGP_NEIGHBOR_AF|default|")
		if len(p) != 2 || p[1] != evpnAF {
			continue
		}
		if db[key]["admin_status"] == "up" {
			line("  neighbor %s activate", p[0])
		}
		line("  neighbor %s route-map %s in\n  neighbor %s route-map %s out\n  neighbor %s send-community extended", p[0], db[key]["route_map_in@"], p[0], db[key]["route_map_out@"], p[0])
	}
	if all {
		line("  advertise-all-vni")
		for _, key := range keys {
			p := parts(key, "BGP_GLOBALS_EVPN_VNI|default|"+evpnAF+"|")
			if p == nil {
				continue
			}
			line("  vni %s\n   rd %s", p[0], db[key]["route-distinguisher"])
			for _, k := range keys {
				if rt := parts(k, "BGP_GLOBALS_EVPN_VNI_RT|default|"+evpnAF+"|"+p[0]+"|"); rt != nil {
					line("   route-target %s %s", db[k]["route-target-type"], rt[0])
				}
			}
			line("  exit-vni")
		}
	}
	evpn := out.String()
	out.Reset()
	out.WriteString(unicast)
	if evpn != "" {
		line(" address-family l2vpn evpn\n%s exit-address-family", evpn)
	}
	line("!")
	for _, key := range keys {
		if p := parts(key, "PREFIX|"); len(p) == 4 {
			kind := "ip"
			if strings.Contains(p[2], ":") {
				kind = "ipv6"
			}
			suffix := ""
			if _, bits, ok := strings.Cut(p[3], ".."); ok {
				suffix = " le " + bits
			}
			line("%s prefix-list %s seq %s %s %s%s", kind, p[0], p[1], db[key]["action"], p[2], suffix)
		}
		if p := parts(key, "EXTENDED_COMMUNITY_SET|"); p != nil {
			for member := range strings.SplitSeq(db[key]["community_member@"], ",") {
				line("bgp extcommunity-list standard %s permit rt %s", p[0], strings.TrimPrefix(member, "route-target:"))
			}
		}
		if p := parts(key, "ROUTE_MAP|"); p != nil {
			line("route-map %s %s %s", p[0], db[key]["route_operation"], p[1])
			if m := db[key]["match_ext_community"]; m != "" {
				line(" match extcommunity %s", m)
			}
			line("!")
		}
	}
	return out.String()
}

// enabledPeersWithoutPolicy returns the enabled neighbors of db without an
// active address family, and the active families of enabled neighbors
// without an outbound filter or a prefix limit.
func enabledPeersWithoutPolicy(db vlanChangeDB) []string {
	var out []string
	for _, key := range slices.Sorted(maps.Keys(db)) {
		peer, ok := strings.CutPrefix(key, bgpNeighborTable)
		if !ok || db[key][bgpAdminStatus] != bgpAdminUp {
			continue
		}
		active := false
		for k, row := range db {
			if !strings.HasPrefix(k, bgpNeighborAFTable+peer+"|") || row[bgpAdminStatus] != bgpAdminUp {
				continue
			}
			active = true
			if strings.HasSuffix(k, "|"+evpnAF) {
				if row["route_map_in@"] == "" || row["route_map_out@"] == "" {
					out = append(out, k)
				}
			} else if row["prefix_list_out"] == "" || row["max_prefix_limit"] == "" || db["PREFIX_SET|"+row["prefix_list_out"]] == nil {
				out = append(out, k)
			}
		}
		if !active {
			out = append(out, key)
		}
	}
	return out
}

// firstBootEntries is what a switchlet derives for a leaf with an L2VNI and
// one peer, without the VLAN and L3 interfaces that evpnTestDB has.
func firstBootEntries(t *testing.T, state string, edits ...func(*api.SwitchConfigSpec)) []*swtypes.NetworkRequest {
	t.Helper()
	in, out := []api.RouteIdentifier{"65001:100"}, []api.RouteIdentifier{"65001:100", "65001:101"}
	sc := &api.SwitchConfig{ObjectMeta: metav1.ObjectMeta{Name: "leaf1", UID: "sc", Generation: 1}, Spec: api.SwitchConfigSpec{
		SchemaVersion: 1,
		VLANs:         []api.SwitchConfigVLAN{{ID: 10, L2VNI: &api.SwitchConfigL2VNI{VNI: 100, RouteDistinguisher: "65001:100", ImportRouteTargets: in, ExportRouteTargets: out, Advertise: true}}},
		BGP:           []api.SwitchConfigBGP{{LocalASN: 65001, RouterID: "192.0.2.1", Prefixes: []api.NetworkPrefix{"192.0.2.1/32"}}},
		BGPPeers: []api.SwitchConfigBGPPeer{{Address: "192.0.2.2", LocalAddress: "192.0.2.1", RemoteASN: 65002, AddressFamilies: []string{"ipv4Unicast"},
			ImportPrefixes: []api.NetworkPrefix{"192.0.2.2/32"}, AdminState: api.AdminState(state)}},
		VXLAN:     &api.SwitchConfigVXLAN{TunnelName: "vtep1", SourceAddress: "192.0.2.1", EVPNNVO: "nvo1", EVPNAdminState: api.AdminStateUp},
		EVPNPeers: []api.SwitchConfigEVPNPeer{{Address: "192.0.2.2", LocalAddress: "192.0.2.1", Role: "Leaf", AdminState: api.AdminState(state), ImportRouteTargets: in, ExportRouteTargets: out}},
	}}
	for _, edit := range edits {
		edit(&sc.Spec)
	}
	d, err := switchlet.Translate(sc, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	var entries []*swtypes.NetworkRequest
	for _, e := range d.Entries {
		if e.Network.Kind != networkKindVLAN {
			entries = append(entries, e.Network)
		}
	}
	return entries
}

// firstBootFixture is a switch with evpnTestDB's interfaces and nothing of
// BGP or VXLAN, behind the transaction engine.
func firstBootFixture(t *testing.T) (*kindTransaction, *simulatedFRR) {
	t.Helper()
	seed := evpnTestDB()
	for key := range seed {
		if strings.HasPrefix(key, "BGP_") || strings.HasPrefix(key, "VXLAN_") {
			delete(seed, key)
		}
	}
	k := newKindTransaction(t, seed)
	k.m.planNetwork = nil // the real planners, preflights and probes
	k.m.clientPool["APPL_DB"] = newVLANRedis(t)
	for name, rows := range evpnASICFixture().db {
		client := newVLANRedis(t)
		k.m.clientPool[name] = client
		for key, row := range rows {
			if err := client.HSet(t.Context(), key, row).Err(); err != nil {
				t.Fatal(err)
			}
		}
	}
	return k, &simulatedFRR{t: t, m: k.m, lag: 1, ups: map[string]bool{}}
}

// applyStaged writes entries as the server package does
// (applyGeneration). It stops with errStop before write number stop, if that
// is not negative.
func applyStaged(ctx context.Context, m *SonicBackend, entries []*swtypes.NetworkRequest, stop int) error {
	ctx = WithSharedIdentity(ctx)
	state, err := m.BGPState(ctx)
	if err != nil {
		return err
	}
	plan, err := peerstaging.New(entries, state)
	if err != nil {
		return err
	}
	if plan == nil {
		plan = &peerstaging.Plan{}
		for i, r := range entries {
			plan.First = append(plan.First, peerstaging.Step{Index: i, Spec: r.Spec})
		}
	}
	writes := 0
	run := func(ctx context.Context, steps []peerstaging.Step) error {
		for _, s := range steps {
			if writes++; writes == stop {
				return errStop
			}
			r := *entries[s.Index]
			r.Spec = s.Spec
			if _, st := m.EnsureNetworkResource(ctx, &r); st != nil {
				return fmt.Errorf("%s: %s", r.Kind, st.Message)
			}
		}
		return nil
	}
	if err := run(ctx, plan.First); err != nil {
		return err
	}
	for look := 1; len(plan.Enable) > 0; look++ {
		shared, failed := WithSharedReads(ctx), ""
		for _, i := range plan.InEffect {
			r := *entries[i]
			if spec, ok := plan.Staged[i]; ok {
				r.Spec = spec
			}
			if out, st := m.GetNetworkResource(shared, &r); st != nil || !out.ConfigurationVerified || !out.RuntimeVerified {
				failed = fmt.Sprintf("%s: %+v %v", r.Kind, out, st)
			}
		}
		if failed == "" {
			break
		}
		if look == 5 {
			return errors.New(failed)
		}
	}
	for _, steps := range plan.Enable {
		if err := run(WithSharedReads(ctx), steps); err != nil {
			return err
		}
	}
	return nil
}

var errStop = errors.New("stopped by the test")

// The first generation of a switch, with an L2VNI, a network to announce
// and a BGP and EVPN peer that is Up, is applied in one transaction. The
// peer is never enabled without its policy, nothing is saved before the
// confirmation, and the next delivery writes nothing.
func TestFirstGenerationEnablesPeers(t *testing.T) {
	k, frr := firstBootFixture(t)
	ctx := frr.context(t.Context())
	entries := firstBootEntries(t, "Up")
	apply := func(ctx context.Context) error { return applyStaged(ctx, k.m, entries, -1) }
	if r, err := k.engine.Apply(ctx, k.plan(1, apply), "c1"); err != nil || r.Outcome != txn.OutcomeAwaitingConfirmation {
		t.Fatalf("%+v %v", r, err)
	}
	if *k.saves != 0 {
		t.Fatal("saved before the confirmation")
	}
	db := k.config(t)
	if db["BGP_NEIGHBOR|default|192.0.2.2"]["admin_status"] != "up" || db["BGP_NEIGHBOR_AF|default|192.0.2.2|l2vpn_evpn"]["admin_status"] != "up" {
		t.Fatalf("the peers are not enabled: %v", db)
	}
	if db["BGP_GLOBALS_AF_NETWORK|default|ipv4_unicast|192.0.2.1/32"] == nil {
		t.Fatal("the network is not announced")
	}
	for _, r := range entries {
		out, st := k.m.GetNetworkResource(ctx, r)
		if st != nil || !out.ConfigurationVerified {
			t.Fatalf("%s: %+v %v", r.Kind, out, st)
		}
	}
	if r, err := k.engine.Apply(ctx, k.plan(1, apply), "c2"); err != nil || r.Outcome != txn.OutcomeApplied || *k.saves != 1 {
		t.Fatalf("%+v %v, %d saves", r, err, *k.saves)
	}

	before := k.config(t)
	state, err := k.m.BGPState(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if plan, err := peerstaging.New(entries, state); plan != nil || err != nil {
		t.Fatalf("enabled peers are staged again: %+v %v", plan, err)
	}
	if r, err := k.engine.Apply(ctx, k.plan(2, apply), "c3"); err != nil || r.Outcome != txn.OutcomeAwaitingConfirmation {
		t.Fatalf("%+v %v", r, err)
	}
	if !reflect.DeepEqual(before, k.config(t)) || frr.stopped {
		t.Fatal("the next generation changed the peers")
	}
}

// Wherever the first generation fails, everything is rolled back. A session
// that was enabled is shut down in FRR before its filters are removed.
func TestFirstGenerationRollsBackAtEveryWrite(t *testing.T) {
	entries := firstBootEntries(t, "Up")
	// BGP is written twice, and both peers are.
	last := len(entries) + 3 + 1
	for stop := 1; stop <= last; stop++ {
		t.Run(fmt.Sprintf("write %d", stop), func(t *testing.T) {
			t.Parallel()
			k, frr := firstBootFixture(t)
			frr.lag = 0
			ctx := frr.context(t.Context())
			before := k.config(t)
			withPolicy := false
			frr.onRead = func(db vlanChangeDB) {
				if row := db["BGP_NEIGHBOR|default|192.0.2.2"]; frr.stopped && row["admin_status"] == "down" {
					withPolicy = db["BGP_NEIGHBOR_AF|default|192.0.2.2|ipv4_unicast"]["prefix_list_out"] != ""
				}
			}
			r, err := k.engine.Apply(ctx, k.plan(1, func(ctx context.Context) error {
				err := applyStaged(ctx, k.m, entries, stop)
				if stop == last && err == nil {
					frr.read()     // the session is up
					return errStop // every write was made
				}
				return err
			}), "c1")
			if err != nil || r.Outcome != txn.OutcomeRolledBack || !strings.Contains(r.Reason, errStop.Error()) {
				t.Fatalf("%+v %v", r, err)
			}
			if after := k.config(t); !reflect.DeepEqual(before, after) {
				t.Fatalf("not rolled back:\n%v\n%v", before, after)
			}
			if *k.saves != 0 {
				t.Fatal("an unconfirmed generation was saved")
			}
			if enabled := stop == last; frr.stopped != enabled || withPolicy != enabled {
				t.Fatalf("peer enabled: %v, shut down first: %v, with its policy: %v", enabled, frr.stopped, withPolicy)
			}
		})
	}
}

// The switchlet stops right after it enabled the peers. The switchlet that starts
// next, or the rollback watchdog, shuts the session down and restores the
// switch.
func TestFirstGenerationRecoversAfterCrash(t *testing.T) {
	k, frr := firstBootFixture(t)
	frr.lag = 0
	ctx := frr.context(t.Context())
	before := k.config(t)
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("did not stop")
			}
		}()
		_, _ = k.engine.Apply(ctx, k.plan(1, func(ctx context.Context) error {
			if err := applyStaged(ctx, k.m, firstBootEntries(t, "Up"), -1); err != nil {
				t.Error(err)
			}
			frr.read()
			panic("stopped")
		}), "c1")
	}()
	if k.config(t)["BGP_NEIGHBOR|default|192.0.2.2"]["admin_status"] != "up" {
		t.Fatal("the peer is not enabled")
	}
	group, err := k.m.NetworkTransactionGroup()
	if err != nil {
		t.Fatal(err)
	}
	k.engine, err = txn.Open(k.dir, []txn.Group{group}, txn.Options{Clock: k.clock, Logf: t.Logf, ConfirmSettle: -1})
	if err != nil {
		t.Fatal(err)
	}
	if err := k.engine.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	if after := k.config(t); !reflect.DeepEqual(before, after) || !frr.stopped || *k.saves != 0 {
		t.Fatalf("not restored: shut down first %v, %d saves\n%v\n%v", frr.stopped, *k.saves, before, after)
	}
}

// Why the staging is there: written as it is, the first generation is
// refused with its peers Up, and with its peers Down it misses the networks,
// which the switchlet leaves out while the BGP instance does not exist.
func TestFirstGenerationNeedsStaging(t *testing.T) {
	asIs := func(ctx context.Context, m *SonicBackend, entries []*swtypes.NetworkRequest) error {
		for _, r := range entries {
			if _, st := m.EnsureNetworkResource(ctx, r); st != nil {
				return fmt.Errorf("%s: %s", r.Kind, st.Message)
			}
		}
		return nil
	}
	k, frr := firstBootFixture(t)
	ctx := frr.context(t.Context())
	r, err := k.engine.Apply(ctx, k.plan(1, func(ctx context.Context) error { return asIs(ctx, k.m, firstBootEntries(t, "Up")) }), "c1")
	if err != nil || r.Outcome != txn.OutcomeRolledBack || !strings.Contains(r.Reason, "BGPPeer: ") {
		t.Fatalf("%+v %v", r, err)
	}

	k, frr = firstBootFixture(t)
	ctx = frr.context(t.Context())
	entries := firstBootEntries(t, "Down")
	if r, err := k.engine.Apply(ctx, k.plan(1, func(ctx context.Context) error { return asIs(ctx, k.m, entries) }), "c1"); err != nil || r.Outcome != txn.OutcomeAwaitingConfirmation {
		t.Fatalf("%+v %v", r, err)
	}
	for _, r := range entries {
		out, st := k.m.GetNetworkResource(ctx, r)
		if st != nil || out.ConfigurationVerified == (r.Kind == "BGP") {
			t.Fatalf("%s: %+v %v", r.Kind, out, st)
		}
	}
}

// A generation that adds a peer to a running switch does not touch the
// session that is there, and one that needs it shut down is refused.
func TestLaterPeerKeepsRunningSession(t *testing.T) {
	unicast := func(peers ...string) []*swtypes.NetworkRequest {
		return firstBootEntries(t, "Up", func(s *api.SwitchConfigSpec) {
			s.VLANs, s.VXLAN, s.EVPNPeers = nil, nil, nil
			for _, a := range peers {
				p := s.BGPPeers[0]
				p.Address, p.ImportPrefixes = api.NetworkIP(a), nil
				s.BGPPeers = append(s.BGPPeers, p)
			}
		})
	}
	k, frr := firstBootFixture(t)
	ctx := frr.context(t.Context())
	deliver := func(number int64, entries []*swtypes.NetworkRequest) txn.Report {
		t.Helper()
		var r txn.Report
		for _, c := range []string{"a", "b"} {
			var err error
			r, err = k.engine.Apply(ctx, k.plan(number, func(ctx context.Context) error { return applyStaged(ctx, k.m, entries, -1) }), fmt.Sprint(number, c))
			if err != nil {
				t.Fatal(err)
			}
		}
		return r
	}
	if r := deliver(1, unicast()); r.Outcome != txn.OutcomeApplied {
		t.Fatalf("%+v", r)
	}
	if r := deliver(2, unicast("192.0.2.3")); r.Outcome != txn.OutcomeApplied {
		t.Fatalf("%+v", r)
	}
	if db := k.config(t); db["BGP_NEIGHBOR|default|192.0.2.3"]["admin_status"] != "up" {
		t.Fatal("the new peer is not enabled")
	}
	before := k.config(t)
	r := deliver(3, firstBootEntries(t, "Up"))
	if r.Outcome != txn.OutcomeRolledBack || !strings.Contains(r.Reason, "set the BGP peer to Down") {
		t.Fatalf("EVPN on a running session: %+v", r)
	}
	if frr.stopped || !reflect.DeepEqual(before, k.config(t)) {
		t.Fatal("the running session was changed")
	}
}

// What the staging costs in container commands, next to the same generation
// with its peers Down. The generation with the most EVPN peers a switchlet
// accepts must stay affordable (internal/switchlet, translate_evpn.go).
func TestFirstGenerationCommandBudget(t *testing.T) {
	for _, peers := range []int{1, 6} {
		cost := map[string]int{}
		for _, state := range []string{"Down", "Up"} {
			k, frr := firstBootFixture(t)
			frr.lag, frr.peers = 0, peers
			entries := firstBootEntries(t, state, func(s *api.SwitchConfigSpec) {
				for n := 1; n < peers; n++ {
					b, e := s.BGPPeers[0], s.EVPNPeers[0]
					b.Address = api.NetworkIP(fmt.Sprintf("192.0.2.%d", 2+n))
					e.Address = b.Address
					s.BGPPeers, s.EVPNPeers = append(s.BGPPeers, b), append(s.EVPNPeers, e)
				}
			})
			if r, err := k.engine.Apply(frr.context(t.Context()), k.plan(1, func(ctx context.Context) error { return applyStaged(ctx, k.m, entries, -1) }), "c1"); err != nil || r.Outcome != txn.OutcomeAwaitingConfirmation {
				t.Fatalf("%+v %v", r, err)
			}
			cost[state] = frr.commands
		}
		t.Logf("%d peers, container commands: %v", peers, cost)
		if extra := cost["Up"] - cost["Down"]; extra > 20 {
			t.Fatalf("enabling %d BGP and EVPN peers takes %d more container commands", peers, extra)
		}
	}
}
