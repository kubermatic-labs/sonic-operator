// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"encoding/json"
	"reflect"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/host"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet"
)

// The switchlet derives from a compiled SwitchConfig the port, management
// and system requests that push delivery sends for the same device objects.
// Only the identity differs: owner, target and revision.
func TestSwitchletSendsWhatPushDeliverySends(t *testing.T) {
	f, _ := hostParityFixture()
	compiled := compileSwitchConfig(1, f.sources, fixtureResolver)
	d, err := switchlet.Translate(&api.SwitchConfig{ObjectMeta: metav1.ObjectMeta{Name: "leaf1", UID: "sc", Generation: 1}, Spec: compiled.Spec}, 0,
		&switchlet.SecretValues{Values: compiled.Secret, Version: "1"})
	if err != nil {
		t.Fatal(err)
	}
	sent := map[string]*agent.NetworkRequest{}
	for _, e := range d.Entries {
		sent[e.Source] = e.Network
	}
	recorded := recordedPushRequests(t, "host")
	if len(sent) != len(recorded) {
		t.Fatalf("%d entries, push delivery sends %d", len(sent), len(recorded))
	}
	for _, want := range recorded {
		got := sent[want.Source]
		if got == nil {
			t.Errorf("%s is not sent", want.Source)
			continue
		}
		if !agent.HostKind(got.Kind) {
			if g, w := portFieldsSent(t, got.Spec), portFieldsSent(t, want.Spec); !reflect.DeepEqual(g, w) {
				t.Errorf("%s:\n got %v\nwant %v", want.Source, g, w)
			}
			continue
		}
		g, err := host.DecodeRequest(got.Spec)
		if err != nil {
			t.Fatalf("%s: %v", want.Source, err)
		}
		var w host.Request
		if err := host.StrictDecode(want.Spec, &w); err != nil {
			t.Fatalf("%s: %v", want.Source, err)
		}
		g.Owner, g.Target, g.Revision = "", "", ""
		if !reflect.DeepEqual(g, w) {
			t.Errorf("%s: the request differs from push delivery's", want.Source)
		}
	}
}

// hostParityFixture returns the ports, the system settings and the
// management interface of a switch.
func hostParityFixture() (*compileFixture, []parityObject) {
	f := &compileFixture{switchName: "leaf1"}
	manage := f.common(api.NetworkManagementPolicyManage)
	ref := &corev1.LocalObjectReference{Name: "leaf1"}
	var objects []parityObject
	add := func(kind, target string, obj client.Object) {
		f.add(kind, obj)
		objects = append(objects, parityObject{Kind: kind, Source: kind + "/" + target, Obj: obj})
	}
	port := func(name string, admin bool, spec api.SwitchInterfaceSpec) {
		p := &api.SwitchInterface{ObjectMeta: om(name), Spec: spec}
		p.Spec.SwitchRef, p.Spec.Handle = ref, name
		if admin {
			p.Annotations = map[string]string{interfaceManageAdminAnnotation: "true"}
		}
		add("Port", spec.NativeName, p)
	}
	port("all", true, api.SwitchInterfaceSpec{NativeName: "Ethernet0", ManagementPolicy: api.NetworkManagementPolicyManage, AdminState: api.AdminStateUp, Speed: ptrTo(uint32(100000)), MTU: ptrTo(uint32(9100)), FEC: "rs"})
	// The admin state is in the spec but not managed.
	port("fields", false, api.SwitchInterfaceSpec{NativeName: "Ethernet4", ManagementPolicy: api.NetworkManagementPolicyManage, AdminState: api.AdminStateDown, MTU: ptrTo(uint32(9100))})
	// Only the admin state is managed; the MTU is observed.
	port("admin", true, api.SwitchInterfaceSpec{NativeName: "Ethernet8", ManagementPolicy: api.NetworkManagementPolicyObserve, AdminState: api.AdminStateDown, MTU: ptrTo(uint32(9100))})
	add(compileKindSystem, "system", &api.SwitchSystem{ObjectMeta: om("system"), Spec: api.SwitchSystemSpec{NetworkResourceSpec: manage,
		NTP: &api.SystemNTP{AdminState: "enabled", DHCP: "disabled", ServerRole: "disabled", SourceInterface: "eth0", Servers: []string{"192.0.2.123", "192.0.2.124"}, MakeStep: &api.NTPMakeStep{ThresholdSeconds: 1, Limit: 3}},
		SNMP: &api.SystemSNMP{Location: "rack 1", Contact: "noc", CommunitySecretRef: ptrTo(secretRef("community")), Users: []api.SystemSNMPUser{
			{Name: "monitor", AuthPasswordSecretRef: secretRef("auth"), PrivPasswordSecretRef: ptrTo(secretRef("priv"))},
			{Name: "reader", SecurityLevel: "authNoPriv", AuthPasswordSecretRef: secretRef("auth")},
		}},
	}})
	add(compileKindManagement, "eth0", &api.SwitchManagement{ObjectMeta: om("management"), Spec: api.SwitchManagementSpec{NetworkResourceSpec: manage, MAC: "02:00:00:00:00:01",
		Addresses: []api.ManagementAddress{{Prefix: "192.0.2.10/24", Gateway: "192.0.2.1"}, {Prefix: "2001:db8::10/64"}}}})
	return f, objects
}

// portFieldsSent returns the fields of a Port request, without those the
// agent accepts from push delivery but does not write.
func portFieldsSent(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	out := map[string]any{}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	delete(out, "handle")
	delete(out, "adminState")
	return out
}
