// SPDX-License-Identifier: Apache-2.0

package switchlet

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/txn"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
)

// The policies of a VLAN are sent as push delivery sends them, and the owner
// follows the UID of the SwitchVLAN, not the VLAN ID.
func TestTranslateVLANPoliciesAndOwner(t *testing.T) {
	translate := func(owner string) map[string]*agent.NetworkRequest {
		sc := vlanSwitchConfig()
		sc.Spec.VLANs = []api.SwitchConfigVLAN{
			{ID: 10, OwnerID: owner, ReconcilePolicy: api.SwitchConfigVLANReconcilePolicyOwned},
			{ID: 20, OwnerID: "uid-20", ReconcilePolicy: api.SwitchConfigVLANReconcilePolicyOwned, DeletionPolicy: api.VLANDeletionPolicyDelete},
			{ID: 21, OwnerID: "uid-21", ReconcilePolicy: api.SwitchConfigVLANReconcilePolicyOwned, DeletionPolicy: api.VLANDeletionPolicyOrphan},
			{ID: 30, OwnerID: "uid-30"},
		}
		d, err := Translate(sc, 0, nil)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]*agent.NetworkRequest{}
		for _, e := range d.Entries {
			if e.Network.Kind == "VLAN" {
				out[e.Source] = e.Network
				if !slices.Contains(d.Ownership.Claims, "VLAN/"+e.Network.OwnerID) {
					t.Fatalf("%s is not claimed", e.Source)
				}
			}
		}
		return out
	}
	first, second := translate("uid-a"), translate("uid-b")
	for source, want := range map[string]string{
		"VLAN/10": `{"vlanID":10,"reconcilePolicy":"Owned","members":[{"interfaceName":"Ethernet8","taggingMode":"untagged"}]}`,
		"VLAN/20": `{"vlanID":20,"reconcilePolicy":"Owned","deletionPolicy":"Delete","members":[{"interfaceName":"Ethernet0","taggingMode":"tagged"},{"interfaceName":"PortChannel1","taggingMode":"tagged"}]}`,
		"VLAN/21": `{"vlanID":21,"reconcilePolicy":"Owned","members":[{"interfaceName":"Ethernet0","taggingMode":"tagged"},{"interfaceName":"PortChannel1","taggingMode":"untagged"}]}`,
		"VLAN/30": pushVLANSpecs["30"],
	} {
		if got := string(first[source].Spec); got != want {
			t.Errorf("%s:\n got %s\nwant %s", source, got, want)
		}
		if same := first[source].OwnerID == second[source].OwnerID; same != (source != "VLAN/10") {
			t.Errorf("%s: owners %s and %s", source, first[source].OwnerID, second[source].OwnerID)
		}
		if own := OwnerID("VLAN", source[len("VLAN/"):]); first[source].OwnerID == own {
			t.Errorf("%s has the VLAN's own key as owner", source)
		}
	}
}

// A policy the switchlet does not know is refused by name, never applied as
// another one. Authoritative is one.
func TestTranslateRefusesUnknownVLANPolicies(t *testing.T) {
	sc := vlanSwitchConfig()
	sc.Spec.VLANs[1].ReconcilePolicy = "Authoritative"
	sc.Spec.VLANs[2].DeletionPolicy = "Purge"
	var u *UnsupportedError
	if _, err := Translate(sc, 0, nil); !errors.As(err, &u) || !slices.Equal(u.Parts, []string{`vlans[10].reconcilePolicy "Authoritative"`, `vlans[20].deletionPolicy "Purge"`}) {
		t.Fatalf("%v", err)
	}
	sc = vlanSwitchConfig()
	sc.Spec.VLANs[1].DeletionPolicy = api.VLANDeletionPolicyDelete
	if _, err := Translate(sc, 0, nil); err == nil || errors.As(err, &u) {
		t.Fatalf("Delete without Owned: %v", err)
	}
}

// A VLAN that the SwitchConfig only observes is not written, also with an
// owner. The owner keeps its claim, under both keys, so that a SwitchVLAN
// that exists but is not applied is not taken for a deleted one.
func TestTranslateHoldsTheClaimOfAnObservedVLAN(t *testing.T) {
	sc := vlanSwitchConfig()
	sc.Spec.VLANs = append(sc.Spec.VLANs, api.SwitchConfigVLAN{ID: 99, OwnerID: "uid-99", ReconcilePolicy: api.SwitchConfigVLANReconcilePolicyOwned, DeletionPolicy: api.VLANDeletionPolicyDelete})
	d, err := Translate(sc, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(d.Entries, func(e agent.SwitchConfigEntry) bool { return e.Source == "VLAN/99" }) {
		t.Fatal("the observed VLAN is written")
	}
	wanted, err := (&Switchlet{}).wantedClaims(t.Context(), sc)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []string{"VLAN/" + agent.SwitchletVLANOwnerID(99, "uid-99"), "VLAN/" + OwnerID("VLAN", "99")} {
		if !slices.Contains(d.Ownership.Claims, c) || !slices.Contains(wanted, c) {
			t.Fatalf("%s is not kept: %v", c, d.Ownership.Claims)
		}
	}
	// A VLAN without an owner is foreign, as before.
	sc.Spec.VLANs[4].OwnerID = ""
	if d, _ = Translate(sc, 0, nil); slices.Contains(d.Ownership.Claims, "VLAN/"+OwnerID("VLAN", "99")) {
		t.Fatal("a foreign VLAN is claimed")
	}
}

// A record that still has the VLAN's own key is wanted while the SwitchConfig
// names an owner: it is neither reported as kept nor released.
func TestWantedClaimsCoverRecordsWithoutAnOwner(t *testing.T) {
	sc := vlanSwitchConfig()
	sc.Spec.VLANs[1].OwnerID = "uid-10"
	wanted, err := (&Switchlet{}).wantedClaims(t.Context(), sc)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []string{"VLAN/" + OwnerID("VLAN", "10"), "VLAN/" + agent.SwitchletVLANOwnerID(10, "uid-10")} {
		if !slices.Contains(wanted, c) {
			t.Fatalf("%s is not wanted: %v", c, wanted)
		}
	}
}

// status.vlans stays below its budget: the VLANs with the most members are
// left out, never cut, so that a missing VLAN reads as unknown.
func TestBoundVLANItems(t *testing.T) {
	item := func(id uint32, members int) api.SwitchConfigVLANStatus {
		return api.SwitchConfigVLANStatus{ID: id, Members: make([]api.SwitchVLANObservedMember, members)}
	}
	items := []api.SwitchConfigVLANStatus{item(1, 50), item(2, 0), item(3, 2), item(4, 1)}
	small, _ := json.Marshal([]api.SwitchConfigVLANStatus{items[1], items[2], items[3]})
	got, omitted := boundVLANItems(items, len(small))
	if omitted != 1 || !reflect.DeepEqual(got, []api.SwitchConfigVLANStatus{items[1], items[2], items[3]}) {
		t.Fatalf("%+v, %d left out", got, omitted)
	}
	if got, omitted = boundVLANItems(items, 1<<20); omitted != 0 || !reflect.DeepEqual(got, items) {
		t.Fatalf("%+v, %d left out", got, omitted)
	}
}

// fakeVLANs is a VLANBackend in memory.
type fakeVLANs struct {
	members []api.SwitchConfigVLANStatus
	owners  []VLANOwner
	ids     []uint32
	gens    []int64
	err     error
}

func (f *fakeVLANs) AdoptVLANOwners(_ context.Context, _ string, _ int64, owners []VLANOwner) error {
	f.owners = owners
	return nil
}

func (f *fakeVLANs) VLANMembers(_ context.Context, _ string, gen int64, ids []uint32) ([]api.SwitchConfigVLANStatus, error) {
	f.ids, f.gens = ids, append(f.gens, gen)
	return f.members, f.err
}

// The members are reported for the applied generation only, written once per
// change and next to the other reporters' status, and a failure to read them
// changes nothing about the generation.
func TestStatusVLANsFollowsTheAppliedGeneration(t *testing.T) {
	e := newCommandEnv(t)
	sc := vlanSwitchConfig()
	sc.ObjectMeta = metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: "leaf"}
	sc.Spec.VLANs[1].OwnerID = "uid-10"
	sc.Spec.VLANs[2] = api.SwitchConfigVLAN{ID: 20, OwnerID: "uid-20", ReconcilePolicy: api.SwitchConfigVLANReconcilePolicyOwned, DeletionPolicy: api.VLANDeletionPolicyDelete}
	sc.Spec.VLANs = append(sc.Spec.VLANs, api.SwitchConfigVLAN{ID: 99, OwnerID: "uid-99"})
	if err := e.admin.Create(t.Context(), sc); err != nil {
		t.Fatal(err)
	}
	applied := &txn.Generation{UID: string(sc.UID), Number: sc.Generation}
	vlans := &fakeVLANs{err: errors.New("journal busy")}
	s, err := New(Config{Endpoint: e.ep, Credentials: e.creds, Name: "leaf", Username: e.user, VLANs: vlans, VLANDeletion: true,
		Applier: appliedApplier{gen: applied}, RequestTimeout: 5 * time.Second, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	go s.informer.Run(t.Context().Done())
	sync := func() (*api.SwitchConfig, time.Duration) {
		t.Helper()
		want := getSwitchConfig(t, e.admin).ResourceVersion
		waitFor(t, "the watch", func() bool { c := s.current(); return c != nil && c.ResourceVersion == want })
		retry := s.Sync(t.Context())
		return getSwitchConfig(t, e.admin), retry
	}
	got, retry := sync()
	c := meta.FindStatusCondition(got.Status.Conditions, api.SwitchConfigConditionConfigured)
	if retry != retryBackoff || got.Status.VLANs != nil || got.Status.AppliedGeneration != got.Generation || c.Status != metav1.ConditionTrue {
		t.Fatalf("a failed read: retry %v, %+v", retry, got.Status)
	}
	for _, name := range []string{api.SwitchConfigCapabilityVLANOwnership, api.SwitchConfigCapabilityVLANDeletion} {
		if !slices.Contains(got.Status.Driver.Capabilities, name) {
			t.Fatalf("capabilities %v", got.Status.Driver.Capabilities)
		}
	}
	vlans.err, vlans.members = nil, []api.SwitchConfigVLANStatus{{ID: 10, Members: []api.SwitchVLANObservedMember{{InterfaceName: "Ethernet8", TaggingMode: "untagged"}}}, {ID: 30}}
	got, retry = sync()
	if retry != 0 || got.Status.VLANs == nil || got.Status.VLANs.Generation != got.Generation || !reflect.DeepEqual(got.Status.VLANs.Items, vlans.members) ||
		got.Status.AppliedGeneration != got.Generation {
		t.Fatalf("retry %v, %+v", retry, got.Status)
	}
	if !slices.Equal(vlans.ids, []uint32{10, 20, 21, 30}) {
		t.Fatalf("read the VLANs %v", vlans.ids)
	}
	want := []VLANOwner{{ID: 10, Owner: agent.SwitchletVLANOwnerID(10, "uid-10")}, {ID: 20, Owner: agent.SwitchletVLANOwnerID(20, "uid-20"), Delete: true}, {ID: 99, Owner: agent.SwitchletVLANOwnerID(99, "uid-99")}}
	if !reflect.DeepEqual(vlans.owners, want) {
		t.Fatalf("owners %+v", vlans.owners)
	}
	if again, _ := sync(); again.ResourceVersion != got.ResourceVersion {
		t.Fatal("an unchanged report was written again")
	}
	vlans.members = vlans.members[1:]
	if got, _ = sync(); len(got.Status.VLANs.Items) != 1 {
		t.Fatalf("a change on the switch is not reported: %+v", got.Status.VLANs)
	}
	// An empty report clears the members of the one before (a merge patch
	// keeps what it does not name), and is written once as well.
	full := vlans.members
	vlans.members = nil
	if got, _ = sync(); len(got.Status.VLANs.Items) != 0 {
		t.Fatalf("an empty report kept old members: %+v", got.Status.VLANs)
	}
	if again, _ := sync(); again.ResourceVersion != got.ResourceVersion {
		t.Fatal("an unchanged empty report was written again")
	}
	vlans.members = full
	got, _ = sync()
	// A generation that is not applied leaves the report of the last one.
	reads := len(vlans.gens)
	got.Spec.VLANs = got.Spec.VLANs[:1]
	got.Spec.Ports, got.Spec.PortChannels = nil, nil
	if err := e.admin.Update(t.Context(), got); err != nil {
		t.Fatal(err)
	}
	applied.Number = got.Generation - 1
	after, _ := sync()
	if after.Status.VLANs.Generation != got.Generation-1 || len(vlans.gens) != reads {
		t.Fatalf("reported %+v for a generation that is not applied, %d reads", after.Status.VLANs, len(vlans.gens)-reads)
	}
}

// Without the backend, the switchlet does not claim to know VLAN ownership.
func TestVLANCapabilities(t *testing.T) {
	for want, cfg := range map[int]Config{0: {VLANDeletion: true}, 1: {VLANs: &fakeVLANs{}}, 2: {VLANs: &fakeVLANs{}, VLANDeletion: true}} {
		st := &api.SwitchConfigStatus{}
		(&Switchlet{cfg: cfg}).base(st)
		if n := len(st.Driver.Capabilities) - len(Driver.Capabilities); n != want {
			t.Errorf("%d VLAN capabilities, want %d", n, want)
		}
	}
}
