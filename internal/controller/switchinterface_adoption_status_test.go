// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"testing"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

const (
	manageAdminAnnotation  = "sonic.k8c.io/manage-admin-state"
	adminRequestAnnotation = "sonic.k8c.io/admin-state-request"
)

func managedPort(request string) *api.SwitchInterface {
	return &api.SwitchInterface{
		ObjectMeta: metav1.ObjectMeta{Name: "leaf-eth0-0", UID: "port-uid", Generation: 7, Finalizers: []string{api.SwitchFinalizer},
			Annotations: map[string]string{manageAdminAnnotation: "true", adminRequestAnnotation: request}},
		Spec: api.SwitchInterfaceSpec{Handle: "eth0-0", NativeName: "Ethernet0", SwitchRef: &corev1.LocalObjectReference{Name: "leaf"}, AdminState: api.AdminStateDown},
	}
}

// The status acknowledges the adoption request of the annotations it was
// computed from, also when only an annotation changed, and never claims that
// the admin state is saved: that is part of the SwitchConfig generation.
func TestAdminAdoptionAnnotationFreshness(t *testing.T) {
	f := newFactsFixture(t, managedPort("adoption-a"))
	f.connect()
	i := f.reconcileInterface("leaf-eth0-0")
	if i.Status.AdminStateRequest != "adoption-a" || !i.Status.AdminStateManaged || i.Status.AdminStateDigest != interfaceAdminDigest(i) {
		t.Fatalf("%+v", i.Status)
	}
	wantCondition(t, i.Status.Conditions, "AdminPersistenceReady", metav1.ConditionUnknown, interfaceReasonAdminDelivered)

	digest := i.Status.AdminStateDigest
	i.Annotations[adminRequestAnnotation] = "adoption-b"
	if err := f.c.Update(t.Context(), i); err != nil {
		t.Fatal(err)
	}
	i = f.reconcileInterface("leaf-eth0-0")
	if i.Status.AdminStateRequest != "adoption-b" || i.Status.AdminStateDigest == digest || i.Generation != 7 {
		t.Fatalf("an annotation-only request was not acknowledged: %+v", i.Status)
	}

	// The opt-in is exact.
	for _, value := range []string{"TRUE", ""} {
		i.Annotations[manageAdminAnnotation] = value
		if err := f.c.Update(t.Context(), i); err != nil {
			t.Fatal(err)
		}
		i = f.reconcileInterface("leaf-eth0-0")
		if i.Status.AdminStateManaged {
			t.Fatalf("%q: managed", value)
		}
		wantCondition(t, i.Status.Conditions, "AdminPersistenceReady", metav1.ConditionFalse, "WritesDisabled")
	}
	if i.Spec.AdminState != api.AdminStateDown {
		t.Fatal("the reconciler changed the desired admin state")
	}
}

func TestAdminAdoptionConcurrentAnnotationCannotPublishOldEvidence(t *testing.T) {
	f := newFactsFixture(t, managedPort("old-request"))
	f.connect()
	r := f.iface
	r.Client = interceptor.NewClient(f.c.(client.WithWatch), interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		if _, ok := obj.(*api.Switch); ok {
			fresh := &api.SwitchInterface{}
			if err := c.Get(ctx, client.ObjectKey{Name: "leaf-eth0-0"}, fresh); err != nil {
				return err
			}
			fresh.Annotations[adminRequestAnnotation] = "new-request"
			if err := c.Update(ctx, fresh); err != nil {
				return err
			}
		}
		return c.Get(ctx, key, obj, opts...)
	}})
	if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKey{Name: "leaf-eth0-0"}}); err == nil {
		t.Fatal("stale status patch was accepted")
	}
	i := &api.SwitchInterface{}
	if err := f.c.Get(t.Context(), client.ObjectKey{Name: "leaf-eth0-0"}, i); err != nil {
		t.Fatal(err)
	}
	if meta.FindStatusCondition(i.Status.Conditions, "AdminPersistenceReady") != nil || i.Status.AdminStateRequest == "old-request" {
		t.Fatal("old request evidence published across metadata edit")
	}
}
