// SPDX-License-Identifier: Apache-2.0

package switchlet

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/switchcommand"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn"
	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
)

type fakeClaimer struct {
	got []VLANClaim
	run func(context.Context) error
}

func (f *fakeClaimer) ClaimVLANs(ctx context.Context, c VLANClaim) ([]ClaimedVLAN, error) {
	f.got = append(f.got, c)
	if f.run != nil {
		if err := f.run(ctx); err != nil {
			return nil, err
		}
	}
	return []ClaimedVLAN{{VLANID: c.VLANs[0].ID, Keys: []string{"VLAN|Vlan10"}, Added: []string{"VLAN|Vlan10"}}}, nil
}

func claimSpec() api.SwitchConfigSpec {
	return api.SwitchConfigSpec{SchemaVersion: 1,
		VLANs: []api.SwitchConfigVLAN{{ID: 10, OwnerID: "uid-a"}, {ID: 20}, {ID: 30, OwnerID: "uid-c"}},
		Ports: []api.SwitchConfigPort{
			{Name: "Ethernet0", VLANs: &api.SwitchConfigVLANMembership{Untagged: ptrTo(uint32(10))}},
			{Name: "Ethernet4", VLANs: &api.SwitchConfigVLANMembership{Tagged: []api.VLANRange{"10"}}},
		},
		Ownership: &api.SwitchConfigOwnership{Observed: []api.SwitchConfigObservedTable{{Table: "VLAN", Keys: []api.OwnershipKey{"Vlan30"}}}}}
}

func members(pairs ...string) []api.SwitchCommandVLANMember {
	var out []api.SwitchCommandVLANMember
	for _, p := range pairs {
		name, mode, _ := strings.Cut(p, "=")
		out = append(out, api.SwitchCommandVLANMember{InterfaceName: name, TaggingMode: mode})
	}
	return out
}

// A claim gets the owner from the generation, never from the request, and its
// members must be those of the generation.
func TestVLANClaimItems(t *testing.T) {
	sc := &api.SwitchConfig{ObjectMeta: metav1.ObjectMeta{Name: "leaf", Generation: 7}, Spec: claimSpec()}
	items, err := vlanClaimItems(sc, []api.SwitchCommandVLAN{{VLANID: 10, SwitchVLANUID: "uid-a", Members: members("Ethernet4=tagged", "Ethernet0=untagged")}})
	if err != nil || len(items) != 1 || items[0].ID != 10 || items[0].Owner != swtypes.SwitchletVLANOwnerID(10, "uid-a") || len(items[0].Members) != 2 {
		t.Fatalf("items %+v: %v", items, err)
	}
	for name, tt := range map[string]struct {
		vlan api.SwitchCommandVLAN
		text string
	}{
		"a member that the generation lacks":    {api.SwitchCommandVLAN{VLANID: 10, SwitchVLANUID: "uid-a", Members: members("Ethernet0=untagged", "Ethernet4=tagged", "Ethernet8=tagged")}, "Ethernet8 tagged"},
		"a member that the claim lacks":         {api.SwitchCommandVLAN{VLANID: 10, SwitchVLANUID: "uid-a", Members: members("Ethernet0=untagged")}, "generation 7 has it with Ethernet0 untagged, Ethernet4 tagged"},
		"another tagging mode":                  {api.SwitchCommandVLAN{VLANID: 10, SwitchVLANUID: "uid-a", Members: members("Ethernet0=tagged", "Ethernet4=tagged")}, "Ethernet0 tagged"},
		"no members named":                      {api.SwitchCommandVLAN{VLANID: 10, SwitchVLANUID: "uid-a"}, "with no members"},
		"another SwitchVLAN":                    {api.SwitchCommandVLAN{VLANID: 10, SwitchVLANUID: "uid-b", Members: members("Ethernet0=untagged", "Ethernet4=tagged")}, "generation 7 has VLAN 10 for the one with the UID uid-a"},
		"no SwitchVLAN named":                   {api.SwitchCommandVLAN{VLANID: 10, Members: members("Ethernet0=untagged", "Ethernet4=tagged")}, "for the SwitchVLAN with the UID "},
		"a VLAN without an owner (old manager)": {api.SwitchCommandVLAN{VLANID: 20, SwitchVLANUID: "uid-c"}, "manages no VLAN 20"},
		"an observed VLAN":                      {api.SwitchCommandVLAN{VLANID: 30, SwitchVLANUID: "uid-c"}, "manages no VLAN 30"},
		"a VLAN the generation does not have":   {api.SwitchCommandVLAN{VLANID: 40, SwitchVLANUID: "uid-c"}, "manages no VLAN 40"},
	} {
		if _, err := vlanClaimItems(sc, []api.SwitchCommandVLAN{tt.vlan}); !errors.Is(err, switchcommand.ErrNotClaimable) || !strings.Contains(err.Error(), tt.text) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// The capability is reported only by a switchlet that can run a claim and
// delete what was claimed.
func TestVLANClaimCapability(t *testing.T) {
	full := Config{Claimer: &fakeClaimer{}, Commander: &fakeCommander{}, VLANs: &fakeVLANs{}, VLANDeletion: true}
	for name, tt := range map[string]struct {
		mod  func(*Config)
		want bool
	}{
		"all":               {func(*Config) {}, true},
		"no commands":       {func(c *Config) { c.Commander = nil }, false},
		"no ownership file": {func(c *Config) { c.VLANDeletion = false }, false},
		"no claimer":        {func(c *Config) { c.Claimer = nil }, false},
	} {
		cfg := full
		tt.mod(&cfg)
		var st api.SwitchConfigStatus
		(&Switchlet{cfg: cfg}).base(&st)
		if got := slices.Contains(st.Driver.Capabilities, api.SwitchConfigCapabilityVLANClaim); got != tt.want {
			t.Errorf("%s: reported %v", name, got)
		}
	}
}

// kube-apiserver refuses malformed claims. The switchlet refuses one during a
// transaction and one it cannot run, and passes on the VLANs of the current
// generation.
func TestClaimVLANsCommand(t *testing.T) {
	e := newCommandEnv(t)
	if err := e.admin.Create(t.Context(), &api.SwitchConfig{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: "leaf"}, Spec: claimSpec()}); err != nil {
		t.Fatal(err)
	}
	if err := e.admin.Create(t.Context(), &api.SwitchCommand{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: "leaf", OwnerReferences: owner(switchUID)}}); err != nil {
		t.Fatal(err)
	}
	claim := func(id string, vlans ...api.SwitchCommandVLAN) api.SwitchCommandRequest {
		return api.SwitchCommandRequest{ID: id, Command: api.SwitchCommandClaimVLANs, VLANs: vlans}
	}
	good := api.SwitchCommandVLAN{VLANID: 10, SwitchVLANUID: "uid-a", Members: members("Ethernet0=untagged", "Ethernet4=tagged")}
	for _, r := range []api.SwitchCommandRequest{
		valid(claim("b1")),
		claim("b2", good),
		valid(claim("b8", api.SwitchCommandVLAN{VLANID: 10, Members: good.Members})),
		valid(claim("b3", good, good)),
		valid(claim("b4", api.SwitchCommandVLAN{VLANID: 10, SwitchVLANUID: "uid-a", Members: members("Ethernet00=tagged")})),
		valid(claim("b5", api.SwitchCommandVLAN{VLANID: 10, SwitchVLANUID: "uid-a", Members: members("Ethernet0=tagged", "Ethernet0=untagged")})),
		valid(claim("b6", api.SwitchCommandVLAN{VLANID: 4095, SwitchVLANUID: "uid-c"})),
		valid(api.SwitchCommandRequest{ID: "b7", Command: api.SwitchCommandDiff, VLANs: []api.SwitchCommandVLAN{good}}),
	} {
		if err := e.issue(r); err == nil {
			t.Fatalf("kube-apiserver admitted %+v", r)
		}
	}
	claimer := &fakeClaimer{}
	for _, tt := range []struct {
		id      string
		applier Applier
		claimer VLANClaimer
		vlan    api.SwitchCommandVLAN
		phase   api.SwitchCommandPhase
		reason  string
	}{
		{"r1", inFlightApplier{entry: &txn.Entry{ID: "t1", Phase: txn.PhaseVerified}}, claimer, good, api.SwitchCommandRefused, api.SwitchCommandReasonTransactionInFlight},
		{"r2", nopApplier{}, nil, good, api.SwitchCommandRefused, api.SwitchCommandReasonNotSupported},
		{"r3", nopApplier{}, claimer, api.SwitchCommandVLAN{VLANID: 10, SwitchVLANUID: "uid-a"}, api.SwitchCommandRefused, api.SwitchCommandReasonNotClaimable},
		{"r4", nopApplier{}, claimer, good, api.SwitchCommandSucceeded, api.SwitchCommandReasonCompleted},
	} {
		s, stop := e.startConfig(&fakeCommander{}, tt.applier, func(c *Config) { c.Claimer = tt.claimer })
		go s.informer.Run(t.Context().Done())
		waitFor(t, "the SwitchConfig", func() bool { return s.current() != nil })
		if err := e.issue(valid(claim(tt.id, tt.vlan))); err != nil {
			t.Fatal(err)
		}
		st := e.waitFor(tt.id)
		stop()
		if st.Phase != tt.phase || st.Reason != tt.reason {
			t.Fatalf("%s: %+v", tt.id, st)
		}
	}
	sc := getSwitchConfig(t, e.admin)
	if len(claimer.got) != 1 || claimer.got[0].Generation != sc.Generation || claimer.got[0].SwitchConfigUID != string(sc.UID) || claimer.got[0].VLANs[0].Owner != swtypes.SwitchletVLANOwnerID(10, "uid-a") {
		t.Fatalf("claimed %+v", claimer.got)
	}
}

// claimEnv is a switch whose SwitchConfig has claimSpec, and a claim for it.
func claimEnv(t *testing.T) (*commandEnv, api.SwitchCommandVLAN) {
	t.Helper()
	e := newCommandEnv(t)
	for _, o := range []client.Object{
		&api.SwitchConfig{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: "leaf"}, Spec: claimSpec()},
		&api.SwitchCommand{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: "leaf", OwnerReferences: owner(switchUID)}},
	} {
		if err := e.admin.Create(t.Context(), o); err != nil {
			t.Fatal(err)
		}
	}
	return e, api.SwitchCommandVLAN{VLANID: 10, SwitchVLANUID: "uid-a", Members: members("Ethernet0=untagged", "Ethernet4=tagged")}
}

// runClaim issues a claim and returns its result. The switchlet sees the
// SwitchConfig seen.
func (e *commandEnv) runClaim(seen *api.SwitchConfig, claimer VLANClaimer, r api.SwitchCommandRequest) api.SwitchCommandStatus {
	e.t.Helper()
	return e.runWith(seen, func(c *Config) { c.Claimer = claimer }, r)
}

// runWith issues r to a switchlet with mod's configuration that sees the
// SwitchConfig seen, and returns the result.
func (e *commandEnv) runWith(seen *api.SwitchConfig, mod func(*Config), r api.SwitchCommandRequest) api.SwitchCommandStatus {
	e.t.Helper()
	return e.runPrepared(seen, mod, func(*Switchlet) {}, r)
}

// runPrepared is runWith that passes the switchlet to pre before it starts.
func (e *commandEnv) runPrepared(seen *api.SwitchConfig, mod func(*Config), pre func(*Switchlet), r api.SwitchCommandRequest) api.SwitchCommandStatus {
	e.t.Helper()
	_, stop := e.startPrepared(&fakeCommander{}, nopApplier{}, mod, func(s *Switchlet) {
		pre(s)
		if err := s.informer.GetStore().Add(seen); err != nil {
			e.t.Fatal(err)
		}
	})
	defer stop()
	if err := e.issue(valid(r)); err != nil {
		e.t.Fatal(err)
	}
	return e.waitFor(r.ID)
}

// A switchlet whose watch is behind has a generation that kube-apiserver no
// longer has. The claim is refused, also when it fits that generation.
func TestClaimAgainstAnOutdatedGenerationIsRefused(t *testing.T) {
	e, vlan := claimEnv(t)
	seen := getSwitchConfig(t, e.admin)
	e.changeConfig(func(sc *api.SwitchConfig) { sc.Spec.VLANs[0].OwnerID = "uid-b" })
	claimer := &fakeClaimer{}
	st := e.runClaim(seen, claimer, api.SwitchCommandRequest{ID: "r1", Command: api.SwitchCommandClaimVLANs, VLANs: []api.SwitchCommandVLAN{vlan}})
	if st.Phase != api.SwitchCommandRefused || st.Reason != api.SwitchCommandReasonNotClaimable || !strings.Contains(st.Message, "changed to generation 2") || len(claimer.got) != 0 {
		t.Fatalf("%+v, claimed %+v", st, claimer.got)
	}
}

// A claim names one SwitchVLAN. When it is replaced by another one with the
// same VLAN and members, a request that is issued again while it is still valid
// does not claim the VLAN for the new one.
func TestClaimIsNotTakenOverByAnotherSwitchVLAN(t *testing.T) {
	e, vlan := claimEnv(t)
	request := valid(api.SwitchCommandRequest{ID: "r1", Command: api.SwitchCommandClaimVLANs, VLANs: []api.SwitchCommandVLAN{vlan}})
	claimer := &fakeClaimer{}
	if st := e.runClaim(getSwitchConfig(t, e.admin), claimer, request); st.Phase != api.SwitchCommandSucceeded {
		t.Fatalf("the claim: %+v", st)
	}
	e.changeConfig(func(sc *api.SwitchConfig) { sc.Spec.VLANs[0].OwnerID = "uid-b" })
	if err := e.admin.Delete(t.Context(), e.get()); err != nil {
		t.Fatal(err)
	}
	if err := e.admin.Create(t.Context(), &api.SwitchCommand{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: "leaf", OwnerReferences: owner(switchUID)}}); err != nil {
		t.Fatal(err)
	}
	st := e.runClaim(getSwitchConfig(t, e.admin), claimer, request)
	if st.Phase != api.SwitchCommandRefused || st.Reason != api.SwitchCommandReasonNotClaimable || !strings.Contains(st.Message, "UID uid-b") || len(claimer.got) != 1 {
		t.Fatalf("%+v, claimed %+v", st, claimer.got)
	}
}

// What a failed write left is reported, also when the claim took longer than
// its timeout: the VLANs may be owned now.
func TestClaimReportsAnUncertainOutcome(t *testing.T) {
	e, vlan := claimEnv(t)
	st := e.runClaim(getSwitchConfig(t, e.admin), &fakeClaimer{run: func(ctx context.Context) error {
		<-ctx.Done()
		return fmt.Errorf("%w: recorded, not synced", switchcommand.ErrClaimUncertain)
	}}, api.SwitchCommandRequest{ID: "r1", Command: api.SwitchCommandClaimVLANs, TimeoutSeconds: 1, VLANs: []api.SwitchCommandVLAN{vlan}})
	if st.Phase != api.SwitchCommandFailed || st.Reason != api.SwitchCommandReasonCommandFailed || !strings.Contains(st.Message, "recorded, not synced") {
		t.Fatalf("%+v", st)
	}
}
