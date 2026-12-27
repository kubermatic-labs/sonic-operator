// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"encoding/json"
	"reflect"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/host"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet"
)

// The switchlet derives from a compiled SwitchConfig the port, management
// and system requests that push delivery sends for the same device objects.
// Only the identity differs: owner, target and revision.
func TestSwitchletSendsWhatPushDeliverySends(t *testing.T) {
	f := &compileFixture{switchName: "leaf1"}
	manage := f.common(api.NetworkManagementPolicyManage)
	ref := &corev1.LocalObjectReference{Name: "leaf1"}
	port := func(name string, admin bool, spec api.SwitchInterfaceSpec) *api.SwitchInterface {
		p := &api.SwitchInterface{ObjectMeta: om(name), Spec: spec}
		p.Spec.SwitchRef, p.Spec.Handle = ref, name
		if admin {
			p.Annotations = map[string]string{interfaceManageAdminAnnotation: "true"}
		}
		f.add("Port", p)
		return p
	}
	ports := []*api.SwitchInterface{
		port("all", true, api.SwitchInterfaceSpec{NativeName: "Ethernet0", ManagementPolicy: api.NetworkManagementPolicyManage, AdminState: api.AdminStateUp, Speed: ptrTo(uint32(100000)), MTU: ptrTo(uint32(9100)), FEC: "rs"}),
		// The admin state is in the spec but not managed.
		port("fields", false, api.SwitchInterfaceSpec{NativeName: "Ethernet4", ManagementPolicy: api.NetworkManagementPolicyManage, AdminState: api.AdminStateDown, MTU: ptrTo(uint32(9100))}),
		// Only the admin state is managed; the MTU is observed.
		port("admin", true, api.SwitchInterfaceSpec{NativeName: "Ethernet8", ManagementPolicy: api.NetworkManagementPolicyObserve, AdminState: api.AdminStateDown, MTU: ptrTo(uint32(9100))}),
	}
	system := &api.SwitchSystem{ObjectMeta: om("system"), Spec: api.SwitchSystemSpec{NetworkResourceSpec: manage,
		NTP: &api.SystemNTP{AdminState: "enabled", DHCP: "disabled", ServerRole: "disabled", SourceInterface: "eth0", Servers: []string{"192.0.2.123", "192.0.2.124"}, MakeStep: &api.NTPMakeStep{ThresholdSeconds: 1, Limit: 3}},
		SNMP: &api.SystemSNMP{Location: "rack 1", Contact: "noc", CommunitySecretRef: ptrTo(secretRef("community")), Users: []api.SystemSNMPUser{
			{Name: "monitor", AuthPasswordSecretRef: secretRef("auth"), PrivPasswordSecretRef: ptrTo(secretRef("priv"))},
			{Name: "reader", SecurityLevel: "authNoPriv", AuthPasswordSecretRef: secretRef("auth")},
		}},
	}}
	f.add(compileKindSystem, system)
	management := &api.SwitchManagement{ObjectMeta: om("management"), Spec: api.SwitchManagementSpec{NetworkResourceSpec: manage, MAC: "02:00:00:00:00:01",
		Addresses: []api.ManagementAddress{{Prefix: "192.0.2.10/24", Gateway: "192.0.2.1"}, {Prefix: "2001:db8::10/64"}}}}
	f.add(compileKindManagement, management)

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
	if len(sent) != len(ports)+2 {
		t.Fatalf("%d entries", len(sent))
	}

	for _, p := range ports {
		want, _, err := networkDesired("Port", p)
		if err == nil && portAdminManaged(p) {
			want, err = withManagedAdminState(want, p)
		}
		if err != nil {
			t.Fatal(err)
		}
		if got, want := portFieldsSent(t, sent["Port/"+p.Spec.NativeName].Spec), portFieldsSent(t, want.Spec); !reflect.DeepEqual(got, want) {
			t.Errorf("%s:\n got %v\nwant %v", p.Spec.NativeName, got, want)
		}
	}

	scheme := runtime.NewScheme()
	_ = api.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "snmp", UID: "secret"}, Data: map[string][]byte{
		"community": fixtureSecrets["snmp/community"], "auth": fixtureSecrets["snmp/auth"], "priv": fixtureSecrets["snmp/priv"]}}
	kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(secret).Build()
	r := &HostReconciler{Client: kube, APIReader: kube}
	wantSystem, _, err := r.hostDesired(t.Context(), system, "switch-uid")
	if err != nil {
		t.Fatal(err)
	}
	wantManagement, _, err := r.hostDesired(t.Context(), management, "switch-uid")
	if err != nil {
		t.Fatal(err)
	}
	for source, want := range map[string]host.Request{"System/system": wantSystem, "Management/eth0": wantManagement} {
		got, err := host.DecodeRequest(sent[source].Spec)
		if err != nil {
			t.Fatalf("%s: %v", source, err)
		}
		got.Owner, got.Target, got.Revision = want.Owner, want.Target, want.Revision
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: the request differs from push delivery's", source)
		}
	}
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
