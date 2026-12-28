// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"encoding/json"
	"reflect"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet"
)

// A released section becomes the request push delivery sends for the same
// SwitchMLAG.
func TestSwitchletSendsTheMLAGPushDeliverySends(t *testing.T) {
	compiled := compileSwitchConfig(1, []compileSource{{Kind: "MLAG", Obj: mlagParityObject().Obj}}, fixtureResolver)
	m := compiled.Spec.MLAG
	if m == nil || m.Mode != "" || m.PeerSwitch != "" || m.CheckID != "" {
		t.Fatalf("the compiled section, which push delivery gets, changed: %+v", m)
	}
	m.PeerSwitch, m.Mode, m.CheckID = "leaf2", api.SwitchConfigMLAGApply, "id"
	d, err := switchlet.Translate(&api.SwitchConfig{ObjectMeta: metav1.ObjectMeta{Name: "leaf1", UID: "sc", Generation: 1}, Spec: compiled.Spec}, 0, nil)
	if err != nil || len(d.Entries) != 1 {
		t.Fatalf("%+v %v", d, err)
	}
	recorded := recordedPushRequests(t, "mlag")
	if len(recorded) != 1 {
		t.Fatalf("%d recorded requests", len(recorded))
	}
	push := recorded[0]
	var got, want any
	if json.Unmarshal(d.Entries[0].Network.Spec, &got) != nil || json.Unmarshal(push.Spec, &want) != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("switchlet sends %s\npush sends     %s", d.Entries[0].Network.Spec, push.Spec)
	}
	if d.Entries[0].Source != push.Source {
		t.Fatalf("source %s, push delivery's is %s", d.Entries[0].Source, push.Source)
	}
}

func mlagParityObject() parityObject {
	obj, _ := mlagSpecPair("leaf1", "leaf2")
	obj.UID = "mlag-uid"
	// Push sends members in the order of the object, the SwitchConfig sorts.
	obj.Spec.Members = []api.MLAGPortChannel{"PortChannel10", "PortChannel20"}
	return parityObject{Kind: "MLAG", Source: "MLAG/1", Obj: obj}
}

func TestMLAGCheckID(t *testing.T) {
	a := &api.SwitchConfigMLAG{DomainID: 1, LocalAddress: "192.0.2.1", PeerAddress: "192.0.2.2", PeerSwitch: "b"}
	b := &api.SwitchConfigMLAG{DomainID: 1, LocalAddress: "192.0.2.2", PeerAddress: "192.0.2.1", PeerSwitch: "a"}
	id := mlagCheckID("a", a, "b", b)
	if mlagCheckID("b", b, "a", a) != id {
		t.Fatal("both sides must have the same ID")
	}
	released := *a
	released.Mode, released.CheckID = api.SwitchConfigMLAGApply, id
	if mlagCheckID("a", &released, "b", b) != id {
		t.Fatal("mode and checkID must not change the ID")
	}
	if a.Mode != "" || released.CheckID != id {
		t.Fatal("the digest changed its input")
	}
	for _, change := range []func(a, b *api.SwitchConfigMLAG){
		func(a, _ *api.SwitchConfigMLAG) { a.Members = []api.MLAGPortChannel{"PortChannel1"} },
		func(_, b *api.SwitchConfigMLAG) { b.PeerLink = "PortChannel2" },
	} {
		x, y := *a, *b
		change(&x, &y)
		if mlagCheckID("a", &x, "b", &y) == id {
			t.Fatal("a change of either side must change the ID")
		}
	}
}
