// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

// The SwitchConfig carries the policies of a managed SwitchVLAN and its UID.
// A SwitchVLAN that exists but is not applied is listed with its UID and
// observed, so that the switch does not take it for a deleted one.
func TestCompileVLANOwnership(t *testing.T) {
	t.Parallel()
	f := &compileFixture{switchName: "leaf1"}
	vlan := func(name string, id uint32, change func(*api.SwitchVLANSpec), members ...api.SwitchVLANMember) {
		v := &api.SwitchVLAN{ObjectMeta: om(name), Spec: api.SwitchVLANSpec{SwitchRef: api.SwitchVLANReference{Name: "leaf1"}, VLANID: id, ManagementPolicy: api.VLANManagementPolicyManage, Members: members}}
		if change != nil {
			change(&v.Spec)
		}
		f.add(compileKindVLAN, v)
	}
	policies := func(p api.VLANReconcilePolicy, d api.VLANDeletionPolicy) func(*api.SwitchVLANSpec) {
		return func(s *api.SwitchVLANSpec) { s.ReconcilePolicy, s.DeletionPolicy = p, d }
	}
	owned, deletes := api.VLANReconcilePolicyOwned, api.VLANDeletionPolicyDelete
	vlan("defaults", 10, nil)
	vlan("additive", 11, policies(api.VLANReconcilePolicyAdditive, deletes))
	vlan("owned", 12, policies(owned, api.VLANDeletionPolicyOrphan))
	vlan("deleted", 13, policies(owned, deletes))
	vlan("observe", 14, func(s *api.SwitchVLANSpec) {
		s.ManagementPolicy, s.ReconcilePolicy, s.DeletionPolicy = api.VLANManagementPolicyObserve, owned, deletes
	})
	// Its SwitchPortChannel is gone (#140).
	vlan("lists-a-deleted-lag", 15, policies(owned, deletes), api.SwitchVLANMember{InterfaceName: "PortChannel1", TaggingMode: "tagged"})
	vlan("authoritative", 16, policies(api.VLANReconcilePolicyAuthoritative, ""))
	vlan("contested-a", 17, policies(owned, deletes))
	vlan("contested-b", 17, policies(owned, deletes))

	for range 2 {
		spec := compileSwitchConfig(1, f.sources, fixtureResolver).Spec
		if len(spec.VLANs) != 8 {
			t.Fatalf("VLANs %+v", spec.VLANs)
		}
		sharedOwned, none := api.SwitchConfigVLANReconcilePolicyOwned, api.SwitchConfigVLANReconcilePolicy("")
		for i, want := range []struct {
			policy   api.SwitchConfigVLANReconcilePolicy
			deletion api.VLANDeletionPolicy
			owner    string
			held     bool
		}{
			{none, "", "defaults", false}, {none, "", "additive", false}, {sharedOwned, "", "owned", false}, {sharedOwned, deletes, "deleted", false},
			{none, "", "observe", true}, {none, "", "lists-a-deleted-lag", true}, {none, "", "authoritative", true}, {none, "", "contested-a", true},
		} {
			got := spec.VLANs[i]
			observed := spec.Ownership != nil && slices.ContainsFunc(spec.Ownership.Observed, func(o api.SwitchConfigObservedTable) bool {
				return o.Table == compileKindVLAN && slices.Contains(o.Keys, api.OwnershipKey(fmt.Sprintf("Vlan%d", got.ID)))
			})
			if got.ID != uint32(10+i) || got.ReconcilePolicy != want.policy || got.DeletionPolicy != want.deletion || got.OwnerID != "uid-"+want.owner || observed != want.held {
				t.Errorf("%s: %+v, observed %v", want.owner, got, observed)
			}
		}
		// The result does not depend on the order of the objects.
		slices.Reverse(f.sources)
	}
}

// The Downgraded condition follows what the switchlet reports.
func TestVLANDowngradedFollowsTheCapabilities(t *testing.T) {
	enableSwitchletDelivery(t, true)
	sw := &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: "leaf-7"}, Spec: api.SwitchSpec{ConfigDelivery: api.ConfigDeliverySwitchlet}}
	config := func(capabilities ...string) *api.SwitchConfig {
		return &api.SwitchConfig{Status: api.SwitchConfigStatus{Driver: &api.SwitchConfigDriverStatus{Capabilities: capabilities}}}
	}
	ownership, deletion := api.SwitchConfigCapabilityVLANOwnership, api.SwitchConfigCapabilityVLANDeletion
	for name, tt := range map[string]struct {
		sc     *api.SwitchConfig
		policy api.VLANDeletionPolicy
		reason string
		says   string
	}{
		"no SwitchConfig":            {nil, api.VLANDeletionPolicyOrphan, api.SwitchVLANReasonSwitchletAdditive, "stays on the switch"},
		"no driver":                  {&api.SwitchConfig{}, api.VLANDeletionPolicyDelete, api.SwitchVLANReasonSwitchletAdditive, "deletionPolicy Delete is not in effect"},
		"old switchlet":              {config("vlans"), api.VLANDeletionPolicyOrphan, api.SwitchVLANReasonSwitchletAdditive, "upgrade the switch's agent"},
		"no ownership file, Delete":  {config(ownership), api.VLANDeletionPolicyDelete, api.SwitchVLANReasonSwitchletNoDeletion, "--switchconfig-ownership-file"},
		"no ownership file, Orphan":  {config(ownership), api.VLANDeletionPolicyOrphan, "", ""},
		"everything":                 {config(ownership, deletion), api.VLANDeletionPolicyDelete, "", ""},
		"deletion without ownership": {config(deletion), api.VLANDeletionPolicyDelete, api.SwitchVLANReasonSwitchletAdditive, "deletionPolicy Delete is not in effect"},
	} {
		v := &api.SwitchVLAN{Spec: api.SwitchVLANSpec{VLANID: 100, ManagementPolicy: api.VLANManagementPolicyManage, ReconcilePolicy: api.VLANReconcilePolicyOwned, DeletionPolicy: tt.policy}}
		// A condition of before is replaced or removed.
		meta.SetStatusCondition(&v.Status.Conditions, metav1.Condition{Type: api.SwitchVLANConditionDowngraded, Status: metav1.ConditionTrue, Reason: "Before"})
		setVLANDowngraded(v, sw, tt.sc)
		cond := meta.FindStatusCondition(v.Status.Conditions, api.SwitchVLANConditionDowngraded)
		if (cond != nil) != (tt.reason != "") || cond != nil && (cond.Reason != tt.reason || !strings.Contains(cond.Message, tt.says)) {
			t.Errorf("%s: %+v", name, cond)
		}
	}
}

// reportedVLAN is a SwitchVLAN without members whose generation is applied,
// and the SwitchConfig in which the switchlet reports the VLAN empty.
func reportedVLAN() (*api.SwitchVLAN, *api.SwitchConfig) {
	v := &api.SwitchVLAN{ObjectMeta: metav1.ObjectMeta{Name: "v", UID: "v-uid", Generation: 4}, Spec: api.SwitchVLANSpec{VLANID: 10}, Status: api.SwitchVLANStatus{Conditions: []metav1.Condition{
		{Type: ConditionCompiled, Status: metav1.ConditionTrue, ObservedGeneration: 4}, {Type: ConditionApplied, Status: metav1.ConditionTrue, ObservedGeneration: 4},
	}}}
	sc := &api.SwitchConfig{ObjectMeta: metav1.ObjectMeta{Generation: 7}, Spec: api.SwitchConfigSpec{VLANs: []api.SwitchConfigVLAN{{ID: 10, OwnerID: "v-uid"}}},
		Status: api.SwitchConfigStatus{AppliedGeneration: 7, VLANs: &api.SwitchConfigVLANsStatus{Generation: 7, Items: []api.SwitchConfigVLANStatus{{ID: 9}, {ID: 10}}}}}
	return v, sc
}

// On a switchlet switch a port counts as gone only when the report, the
// SwitchConfig and the applied generation are the same generation, and that
// generation is the one of this SwitchVLAN.
func TestMemberGoneOnASwitchletSwitch(t *testing.T) {
	t.Parallel()
	gone := func(change func(*api.SwitchVLAN, *api.SwitchConfig)) (bool, vlanDrain) {
		v, sc := reportedVLAN()
		change(v, sc)
		d := vlanDelivery{removes: true, switchlet: true, config: sc}
		return d.memberGone(v, "Ethernet0"), d.drainState(v)
	}
	if ok, drain := gone(func(*api.SwitchVLAN, *api.SwitchConfig) {}); !ok || drain != drainDone {
		t.Fatalf("baseline: %v %v", ok, drain)
	}
	if ok, _ := gone(func(_ *api.SwitchVLAN, sc *api.SwitchConfig) {
		sc.Status.VLANs.Items[1].Members = []api.SwitchVLANObservedMember{{InterfaceName: "Ethernet00"}, {InterfaceName: "Ethernet4"}}
	}); !ok {
		t.Fatal("other members hold the port")
	}
	v, _ := reportedVLAN()
	if (vlanDelivery{removes: true, switchlet: true}).memberGone(v, "Ethernet0") || (vlanDelivery{switchlet: true}).memberGone(nil, "Ethernet0") {
		t.Fatal("gone without a SwitchConfig or a SwitchVLAN")
	}
	// The push observation is no proof on a switchlet switch.
	for name, tt := range map[string]struct {
		change func(*api.SwitchVLAN, *api.SwitchConfig)
		done   bool
	}{
		"still asked for": {func(v *api.SwitchVLAN, _ *api.SwitchConfig) {
			v.Spec.Members = []api.SwitchVLANMember{{InterfaceName: "Ethernet0"}}
		}, true},
		"still on the switch": {func(_ *api.SwitchVLAN, sc *api.SwitchConfig) {
			sc.Status.VLANs.Items[1].Members = []api.SwitchVLANObservedMember{{InterfaceName: "Ethernet0"}}
		}, true},
		"report of an earlier generation":  {change: func(_ *api.SwitchVLAN, sc *api.SwitchConfig) { sc.Status.VLANs.Generation = 6 }},
		"report of a later generation":     {change: func(_ *api.SwitchVLAN, sc *api.SwitchConfig) { sc.Status.VLANs.Generation = 8 }},
		"an earlier generation is applied": {change: func(_ *api.SwitchVLAN, sc *api.SwitchConfig) { sc.Status.AppliedGeneration = 6 }},
		"a newer SwitchConfig":             {change: func(_ *api.SwitchVLAN, sc *api.SwitchConfig) { sc.Generation = 8 }},
		"no generation at all": {change: func(_ *api.SwitchVLAN, sc *api.SwitchConfig) {
			sc.Generation, sc.Status.AppliedGeneration, sc.Status.VLANs.Generation = 0, 0, 0
		}},
		"no report":                      {change: func(_ *api.SwitchVLAN, sc *api.SwitchConfig) { sc.Status.VLANs = nil }},
		"the report leaves the VLAN out": {change: func(_ *api.SwitchVLAN, sc *api.SwitchConfig) { sc.Status.VLANs.Items = sc.Status.VLANs.Items[:1] }},
		"the VLAN of another SwitchVLAN": {change: func(_ *api.SwitchVLAN, sc *api.SwitchConfig) { sc.Spec.VLANs[0].OwnerID = "other" }},
		"a VLAN without an owner":        {change: func(v *api.SwitchVLAN, sc *api.SwitchConfig) { v.UID, sc.Spec.VLANs[0].OwnerID = "", "" }},
		"the SwitchConfig is deleted":    {change: func(_ *api.SwitchVLAN, sc *api.SwitchConfig) { sc.DeletionTimestamp = ptrTo(metav1.Now()) }},
		"the SwitchVLAN is not applied":  {change: func(v *api.SwitchVLAN, _ *api.SwitchConfig) { v.Status.Conditions[1].Status = metav1.ConditionFalse }},
		"an earlier spec is applied":     {change: func(v *api.SwitchVLAN, _ *api.SwitchConfig) { v.Generation = 5 }},
	} {
		ok, drain := gone(tt.change)
		if ok || (drain == drainDone) != tt.done {
			t.Errorf("%s: gone %v, drain %v", name, ok, drain)
		}
	}
	if ok, _ := gone(func(v *api.SwitchVLAN, _ *api.SwitchConfig) { v.DeletionTimestamp = ptrTo(metav1.Now()) }); ok {
		t.Error("gone from a SwitchVLAN that is being deleted")
	}
}

// Whether members are removed is decided per switch: by the manager's flag
// for push, by what the switchlet reports otherwise.
func TestVLANDeliveryOfASwitch(t *testing.T) {
	enableSwitchletDelivery(t, true)
	scheme := vlanDeliveryScheme(t)
	switchlet := func(name string) *api.Switch {
		return &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: api.SwitchSpec{ConfigDelivery: api.ConfigDeliverySwitchlet}}
	}
	config := func(name string, capabilities ...string) *api.SwitchConfig {
		return &api.SwitchConfig{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: name}, Status: api.SwitchConfigStatus{Driver: &api.SwitchConfigDriverStatus{Capabilities: capabilities}}}
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(&corev1.Namespace{ObjectMeta: om(api.SwitchConfigNamespace)},
		&api.Switch{ObjectMeta: om("push")}, switchlet("new"), switchlet("old"), switchlet("fresh"), config("new", api.SwitchConfigCapabilityVLANOwnership), config("old", "vlans")).Build()
	for _, deliver := range []bool{false, true} {
		c := &IntentCompiler{Client: cl, APIReader: cl, DeliverThroughSwitchConfig: deliver}
		got, err := c.vlanDeliveries(t.Context(), []string{"push", "gone", "new", "old", "fresh"})
		if err != nil {
			t.Fatal(err)
		}
		for name, want := range map[string]struct{ removes, switchlet bool }{"push": {deliver, false}, "gone": {deliver, false}, "new": {true, true}, "old": {false, true}, "fresh": {false, true}} {
			policy := api.VLANReconcilePolicyAdditive
			if want.removes {
				policy = api.VLANReconcilePolicyOwned
			}
			if d := got[name]; d.removes != want.removes || d.switchlet != want.switchlet || d.policy() != policy {
				t.Errorf("--deliver-switchconfig %v, %s: %+v", deliver, name, d)
			}
		}
	}
}

// Only changes that can prove a removal, or change who removes, reconcile the
// Subnets of the switch.
func TestSwitchletVLANsChanged(t *testing.T) {
	t.Parallel()
	changed := func(change func(*api.SwitchConfig)) bool {
		_, sc := reportedVLAN()
		sc.Namespace = api.SwitchConfigNamespace
		next := sc.DeepCopy()
		change(next)
		return switchletVLANsChanged.Update(event.UpdateEvent{ObjectOld: sc, ObjectNew: next})
	}
	for name, tt := range map[string]struct {
		change func(*api.SwitchConfig)
		want   bool
	}{
		"nothing":        {func(*api.SwitchConfig) {}, false},
		"a condition":    {func(sc *api.SwitchConfig) { sc.Status.Conditions = []metav1.Condition{{Type: "x"}} }, false},
		"the report":     {func(sc *api.SwitchConfig) { sc.Status.VLANs.Generation++ }, true},
		"the generation": {func(sc *api.SwitchConfig) { sc.Status.AppliedGeneration++ }, true},
		"the capability": {func(sc *api.SwitchConfig) {
			sc.Status.Driver = &api.SwitchConfigDriverStatus{Capabilities: []string{api.SwitchConfigCapabilityVLANOwnership}}
		}, true},
		"another namespace": {func(sc *api.SwitchConfig) { sc.Namespace, sc.Status.VLANs = "x", nil }, false},
	} {
		if got := changed(tt.change); got != tt.want {
			t.Errorf("%s: %v", name, got)
		}
	}
}

func vlanDeliveryScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := errors.Join(clientgoscheme.AddToScheme(scheme), api.AddToScheme(scheme)); err != nil {
		t.Fatal(err)
	}
	return scheme
}
