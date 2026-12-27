// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
)

// Push delivery sends exactly the requests recorded in
// testdata/push-requests, with which the parity tests compare the switchlet.
// To record them again after an intended change of push delivery:
//
//	go test ./internal/controller -run '^TestPushSendsTheRecordedRequests$' -update-golden
//
// This file goes with push delivery; the recorded requests stay.
func TestPushSendsTheRecordedRequests(t *testing.T) {
	_, overlay := overlayParityFixture()
	_, traffic := trafficParityFixture()
	_, host := hostParityFixture()
	_, vlan := vlanParityFixture()
	_, network := networkParityFixture()
	for fixture, objects := range map[string][]parityObject{
		"overlay": overlay, "traffic": traffic, "host": host, "vlan": vlan, "network": network, "mlag": {mlagParityObject()},
	} {
		t.Run(fixture, func(t *testing.T) {
			requests := make([]pushRequest, 0, len(objects))
			for _, o := range objects {
				requests = append(requests, pushRequest{Source: o.Source, Spec: pushSends(t, o, objects)})
			}
			got, path := encodePushRequests(t, requests), pushRequestsPath(fixture)
			if *updateGolden {
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, got, 0o644); err != nil {
					t.Fatal(err)
				}
				return
			}
			want, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, want) {
				t.Errorf("push delivery no longer sends the requests of %s:\n%s", path, got)
			}
		})
	}
}

// pushSends returns the request spec push delivery sends for o, one of the
// device objects of a switch.
func pushSends(t *testing.T, o parityObject, objects []parityObject) []byte {
	t.Helper()
	scheme := runtime.NewScheme()
	_ = api.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	sw := &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: "leaf1", UID: "switch-uid"}}
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "snmp", UID: "secret"}, Data: map[string][]byte{
		"community": fixtureSecrets["snmp/community"], "auth": fixtureSecrets["snmp/auth"], "priv": fixtureSecrets["snmp/priv"]}}
	stored := []client.Object{sw, secret}
	for _, other := range objects {
		stored = append(stored, other.Obj)
	}
	kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(stored...).Build()

	if agent.HostKind(o.Kind) {
		request, _, err := (&HostReconciler{Client: kube, APIReader: kube}).hostDesired(t.Context(), o.Obj, "switch-uid")
		if err != nil {
			t.Fatalf("%s: %v", o.Source, err)
		}
		request.Owner, request.Target, request.Revision = "", "", ""
		spec, err := json.Marshal(request)
		if err != nil {
			t.Fatal(err)
		}
		return spec
	}
	if vlan, ok := o.Obj.(*api.SwitchVLAN); ok {
		request, err := vlanNetworkRequest(vlan)
		if err != nil {
			t.Fatalf("%s: %v", o.Source, err)
		}
		return request.Spec
	}
	request, target, err := networkDesired(o.Kind, o.Obj)
	if err != nil {
		t.Fatalf("%s: %v", o.Source, err)
	}
	if target = strings.ReplaceAll(target, "|", "/"); o.Source != o.Kind+"/"+target {
		t.Errorf("%s: push delivery's target is %s", o.Source, target)
	}
	switch obj := o.Obj.(type) {
	case *api.SwitchInterface:
		if portAdminManaged(obj) {
			if request, err = withManagedAdminState(request, obj); err != nil {
				t.Fatalf("%s: %v", o.Source, err)
			}
		}
	case *api.SwitchEVPN, *api.SwitchEVPNPeer:
		r := &NetworkReconciler{Client: kube, APIReader: kube, AllowNetworkConfig: true, AllowRedundancy: true}
		if _, err := r.resolveEVPNRequest(t.Context(), obj, sw, request); err != nil {
			t.Fatalf("%s: %v", o.Source, err)
		}
	}
	return request.Spec
}
