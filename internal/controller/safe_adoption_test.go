// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"reflect"
	"testing"

	"github.com/go-logr/logr"
	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func adoptionFixture(t *testing.T) (*api.Switch, *api.SwitchInterface, *swtypes.Interface, *runtime.Scheme) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := api.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	s := &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: "leaf", UID: "switch-uid", Finalizers: []string{api.SwitchFinalizer}}, Status: api.SwitchStatus{State: api.SwitchStateReady}}
	i := &api.SwitchInterface{
		ObjectMeta: metav1.ObjectMeta{Name: "leaf-eth0-0", Finalizers: []string{api.SwitchFinalizer}, OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(s, api.GroupVersion.WithKind("Switch"))}},
		Spec:       api.SwitchInterfaceSpec{Handle: "eth0-0", NativeName: "Ethernet0", SwitchRef: &corev1.LocalObjectReference{Name: s.Name}, AdminState: api.AdminStateDown},
		Status:     api.SwitchInterfaceStatus{State: api.SwitchInterfaceStateReady},
	}
	iface := swtypes.Interface{Name: "eth0-0", NativeName: "Ethernet0", AliasName: "customer-uplink", AdminStatus: swtypes.StatusUp, OperationStatus: swtypes.StatusUp}
	return s, i, &iface, scheme
}

func TestSafeAdoptionExistingInterface(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		change   func(*api.SwitchInterface)
		conflict bool
	}{
		{name: "preserve user desired state and annotations", change: func(i *api.SwitchInterface) { i.Annotations = map[string]string{manageAdminAnnotation: "true"} }},
		{name: "different native identity", change: func(i *api.SwitchInterface) { i.Spec.NativeName = "Ethernet4" }, conflict: true},
		{name: "different handle", change: func(i *api.SwitchInterface) { i.Spec.Handle = "eth1-0" }, conflict: true},
		{name: "different switch reference", change: func(i *api.SwitchInterface) { i.Spec.SwitchRef.Name = "other" }, conflict: true},
		{name: "missing switch reference", change: func(i *api.SwitchInterface) { i.Spec.SwitchRef = nil }, conflict: true},
		{name: "unowned", change: func(i *api.SwitchInterface) { i.OwnerReferences = nil }, conflict: true},
		{name: "recreated owner", change: func(i *api.SwitchInterface) { i.OwnerReferences[0].UID = "old-uid" }, conflict: true},
		{name: "wrong owner kind", change: func(i *api.SwitchInterface) { i.OwnerReferences[0].Kind = "Other" }, conflict: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s, i, iface, scheme := adoptionFixture(t)
			tc.change(i)
			before := i.DeepCopy()
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(s, i).Build()
			r := SwitchReconciler{Client: c, Scheme: scheme}
			err := r.EnsureInterface(t.Context(), logr.Discard(), s, *iface)
			if (err != nil) != tc.conflict {
				t.Errorf("EnsureInterface error = %v, want conflict %v", err, tc.conflict)
			}
			got := &api.SwitchInterface{}
			if err := c.Get(t.Context(), client.ObjectKeyFromObject(i), got); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(before.Spec, got.Spec) || !reflect.DeepEqual(before.Annotations, got.Annotations) || !reflect.DeepEqual(before.OwnerReferences, got.OwnerReferences) {
				t.Fatalf("existing interface was modified: %#v", got)
			}
		})
	}
}

func TestSafeAdoptionDiscoveryUnknown(t *testing.T) {
	t.Parallel()
	s, _, iface, scheme := adoptionFixture(t)
	iface.AdminStatus = swtypes.StatusUnknown
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(s).Build()
	r := SwitchReconciler{Client: c, Scheme: scheme}
	if err := r.EnsureInterface(t.Context(), logr.Discard(), s, *iface); err != nil {
		t.Fatal(err)
	}
	i := &api.SwitchInterface{}
	if err := c.Get(t.Context(), client.ObjectKey{Name: "leaf-eth0-0"}, i); err != nil {
		t.Fatal(err)
	}
	if i.Spec.AdminState != api.AdminStateUnknown || i.Spec.NativeName != "Ethernet0" || !metav1.IsControlledBy(i, s) {
		t.Fatalf("unsafe discovered spec/owner: %#v", i)
	}
	if i.Annotations[manageAdminAnnotation] != "" {
		t.Fatal("discovery must not opt in to management")
	}
}

func TestSafeAdoptionConcurrentCreation(t *testing.T) {
	t.Parallel()
	for _, conflict := range []bool{false, true} {
		name := "matching identity"
		if conflict {
			name = "conflicting identity"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, i, iface, scheme := adoptionFixture(t)
			if conflict {
				i.Spec.NativeName = "Ethernet4"
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(s).WithInterceptorFuncs(interceptor.Funcs{
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					if err := c.Create(ctx, i); err != nil {
						return err
					}
					return c.Create(ctx, obj, opts...)
				},
			}).Build()
			r := SwitchReconciler{Client: c, Scheme: scheme}
			err := r.EnsureInterface(t.Context(), logr.Discard(), s, *iface)
			if (err != nil) != conflict {
				t.Errorf("error = %v, want conflict %v", err, conflict)
			}
			got := &api.SwitchInterface{}
			if err := c.Get(t.Context(), client.ObjectKeyFromObject(i), got); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got.Spec, i.Spec) {
				t.Fatal("concurrent creator's desired spec overwritten")
			}
		})
	}
}
