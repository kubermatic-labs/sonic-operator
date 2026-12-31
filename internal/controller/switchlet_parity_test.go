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
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/host"
	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
)

// The switchlet derives from a compiled SwitchConfig the port, management
// and system requests recorded for the same device objects.
// Only the identity differs: owner, target and revision.
func TestSwitchletSendsTheRecordedHostRequests(t *testing.T) {
	f, _ := hostParityFixture()
	compiled := compileSwitchConfig(1, f.sources, fixtureResolver)
	d, err := switchlet.Translate(&api.SwitchConfig{ObjectMeta: metav1.ObjectMeta{Name: "leaf1", UID: "sc", Generation: 1}, Spec: compiled.Spec}, 0,
		&switchlet.SecretValues{Values: compiled.Secret, Version: "1"})
	if err != nil {
		t.Fatal(err)
	}
	sent := map[string]*swtypes.NetworkRequest{}
	for _, e := range d.Entries {
		sent[e.Source] = e.Network
	}
	recorded := recordedRequests(t, "host")
	if len(sent) != len(recorded) {
		t.Fatalf("%d entries, %d are recorded", len(sent), len(recorded))
	}
	for _, want := range recorded {
		got := sent[want.Source]
		if got == nil {
			t.Errorf("%s is not sent", want.Source)
			continue
		}
		if !swtypes.HostKind(got.Kind) {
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
			t.Errorf("%s: the request differs from the recorded one", want.Source)
		}
	}
}

// With managementPolicy Observe, the manage-admin-state annotation has no
// effect: the switchlet gets no request for the port and no claim of it, so it
// releases a port it managed before. Its ownership path is tested in
// TestReleasedPortKeepsItsAdminState of internal/switchlet/sonic (#341).
func TestObserveReleasesTheAdminState(t *testing.T) {
	mtu := ptrTo(uint32(9100))
	for name, tc := range map[string]struct {
		spec     api.SwitchInterfaceSpec
		observed bool
	}{
		"admin state only":    {spec: api.SwitchInterfaceSpec{AdminState: api.AdminStateDown}},
		"with an MTU":         {spec: api.SwitchInterfaceSpec{AdminState: api.AdminStateDown, MTU: mtu}, observed: true},
		"without adminState":  {spec: api.SwitchInterfaceSpec{}},
		"unknown, with a MTU": {spec: api.SwitchInterfaceSpec{AdminState: api.AdminStateUnknown, MTU: mtu}, observed: true},
	} {
		t.Run(name, func(t *testing.T) {
			port := &api.SwitchInterface{ObjectMeta: om("port"), Spec: tc.spec}
			port.Annotations = map[string]string{interfaceManageAdminAnnotation: "true"}
			port.Spec.SwitchRef, port.Spec.Handle, port.Spec.NativeName = &corev1.LocalObjectReference{Name: "leaf1"}, "eth0-0", "Ethernet0"
			deliver := func(policy api.NetworkManagementPolicy) (compileResult, *swtypes.SwitchConfigDelivery) {
				t.Helper()
				port.Spec.ManagementPolicy = policy
				f := &compileFixture{switchName: "leaf1"}
				f.add("Port", port)
				compiled := compileSwitchConfig(1, f.sources, fixtureResolver)
				d, err := switchlet.Translate(&api.SwitchConfig{ObjectMeta: metav1.ObjectMeta{Name: "leaf1", UID: "sc", Generation: 1}, Spec: compiled.Spec}, 0, nil)
				if err != nil {
					t.Fatal(err)
				}
				return compiled, d
			}
			for _, policy := range []api.NetworkManagementPolicy{api.NetworkManagementPolicyObserve, ""} {
				compiled, d := deliver(policy)
				if len(compiled.Spec.Ports) != 0 || len(d.Entries) != 0 || len(d.Ownership.Claims) != 0 {
					t.Fatalf("%q: ports %+v, %d entries, claims %v", policy, compiled.Spec.Ports, len(d.Entries), d.Ownership.Claims)
				}
				outcome, reported := compiled.Outcomes[sourceID("Port", "port")]
				if reported != tc.observed || outcome.Observed != tc.observed {
					t.Fatalf("%q: outcome %+v", policy, outcome)
				}
			}
			if tc.spec.AdminState != api.AdminStateDown {
				return
			}
			compiled, d := deliver(api.NetworkManagementPolicyManage)
			if len(compiled.Spec.Ports) != 1 || compiled.Spec.Ports[0].AdminState != api.AdminStateDown || len(d.Entries) != 1 || len(d.Ownership.Claims) != 1 {
				t.Fatalf("Manage: ports %+v, %d entries, claims %v", compiled.Spec.Ports, len(d.Entries), d.Ownership.Claims)
			}
		})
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
	// Only the admin state is managed.
	port("admin", true, api.SwitchInterfaceSpec{NativeName: "Ethernet8", ManagementPolicy: api.NetworkManagementPolicyManage, AdminState: api.AdminStateDown})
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
// switchlet accepts but does not write.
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
