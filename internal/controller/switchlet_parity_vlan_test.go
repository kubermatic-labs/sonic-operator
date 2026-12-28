// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"reflect"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet"
)

// The switchlet derives from a compiled SwitchConfig the VLAN requests push
// delivery sends for the same SwitchVLANs, with every policy that both know.
// Only the owner and the order of the members differ.
func TestSwitchletSendsTheVLANsPushDeliverySends(t *testing.T) {
	f, _ := vlanParityFixture()
	compiled := compileSwitchConfig(1, f.sources, fixtureResolver)
	for id, o := range compiled.Outcomes {
		if !o.Compiled {
			t.Fatalf("%s is not compiled: %s", id, o.Message)
		}
	}
	d, err := switchlet.Translate(&api.SwitchConfig{ObjectMeta: metav1.ObjectMeta{Name: "leaf1", UID: "sc", Generation: 1}, Spec: compiled.Spec}, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	sent := map[string]*agent.NetworkRequest{}
	for _, e := range d.Entries {
		sent[e.Source] = e.Network
	}
	recorded := recordedPushRequests(t, "vlan")
	if len(sent) != len(recorded) {
		t.Errorf("%d entries, push delivery sends %d", len(sent), len(recorded))
	}
	for _, want := range recorded {
		got := sent[want.Source]
		if got == nil {
			t.Errorf("%s is not sent", want.Source)
			continue
		}
		if g, w := requestAsSets(t, got.Spec), requestAsSets(t, want.Spec); !reflect.DeepEqual(g, w) {
			t.Errorf("%s:\n got %v\nwant %v", want.Source, g, w)
		}
	}
}

func vlanParityFixture() (*compileFixture, []parityObject) {
	f := &compileFixture{switchName: "leaf1"}
	var objects []parityObject
	add := func(target string, spec api.SwitchVLANSpec) {
		spec.SwitchRef, spec.ManagementPolicy = api.SwitchVLANReference{Name: "leaf1"}, api.VLANManagementPolicyManage
		obj := &api.SwitchVLAN{ObjectMeta: om("v" + target), Spec: spec}
		f.add(compileKindVLAN, obj)
		objects = append(objects, parityObject{Kind: compileKindVLAN, Source: compileKindVLAN + "/" + target, Obj: obj})
	}
	member := func(name, mode string) api.SwitchVLANMember {
		return api.SwitchVLANMember{InterfaceName: name, TaggingMode: mode}
	}
	add("10", api.SwitchVLANSpec{VLANID: 10, Members: []api.SwitchVLANMember{member("Ethernet8", "untagged")}})
	add("20", api.SwitchVLANSpec{VLANID: 20, ReconcilePolicy: api.VLANReconcilePolicyAdditive,
		Members: []api.SwitchVLANMember{member("Ethernet4", "tagged"), member("Ethernet0", "tagged")}})
	add("21", api.SwitchVLANSpec{VLANID: 21, ReconcilePolicy: api.VLANReconcilePolicyOwned,
		Members: []api.SwitchVLANMember{member("Ethernet0", "tagged"), member("Ethernet4", "untagged")}})
	add("22", api.SwitchVLANSpec{VLANID: 22, ReconcilePolicy: api.VLANReconcilePolicyOwned, DeletionPolicy: api.VLANDeletionPolicyOrphan,
		Members: []api.SwitchVLANMember{member("Ethernet0", "tagged")}})
	add("23", api.SwitchVLANSpec{VLANID: 23, ReconcilePolicy: api.VLANReconcilePolicyOwned, DeletionPolicy: api.VLANDeletionPolicyDelete,
		Members: []api.SwitchVLANMember{member("Ethernet0", "tagged")}})
	add("30", api.SwitchVLANSpec{VLANID: 30})
	return f, objects
}
