// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

// The change that opens a switch's first provisioning window also hands it to
// switchlet delivery, so the enrollment controller and the switch controller
// reconcile it at the same time. A merge patch replaces the whole list of
// conditions: when the switch controller read the Switch before the window was
// opened and writes SwitchletConnected after it, ProvisioningWindowOpen must
// not be lost. Nothing would write it again before the window expires, because
// the enrollment controller does not reconcile on a change of conditions.
func TestSwitchStatusKeepsAConcurrentlyOpenedWindow(t *testing.T) {
	enableSwitchletDelivery(t, true)
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{clientgoscheme.AddToScheme, api.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	sw := &api.Switch{
		ObjectMeta: metav1.ObjectMeta{Name: "leaf-1", UID: "uid-1", Generation: 2, Finalizers: []string{api.SwitchFinalizer}},
		Spec: api.SwitchSpec{
			ProvisioningGeneration: 1, ConfigDelivery: api.ConfigDeliverySwitchlet,
			SerialNumber: "SN-1", MacAddress: "22:16:73:64:28:6a",
		},
		Status: api.SwitchStatus{State: api.SwitchStateReady},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(sw).WithObjects(sw).Build()
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sw)}

	enroll := &EnrollmentReconciler{Client: c}
	opened := false
	raced := interceptor.NewClient(c, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			err := c.Get(ctx, key, obj, opts...)
			if _, ok := obj.(*api.Switch); ok && err == nil && !opened {
				opened = true
				if _, err := enroll.Reconcile(ctx, req); err != nil {
					t.Fatalf("open the window: %v", err)
				}
			}
			return err
		},
	})
	r := &SwitchReconciler{Client: raced, APIReader: raced, Scheme: scheme}

	conditionStatus := func(condition string) metav1.ConditionStatus {
		t.Helper()
		got := &api.Switch{}
		if err := c.Get(t.Context(), req.NamespacedName, got); err != nil {
			t.Fatal(err)
		}
		if cond := meta.FindStatusCondition(got.Status.Conditions, condition); cond != nil {
			return cond.Status
		}
		return ""
	}

	_, err := r.Reconcile(t.Context(), req)
	if got := conditionStatus(api.SwitchConditionProvisioningWindowOpen); got != metav1.ConditionTrue {
		t.Fatalf("ProvisioningWindowOpen = %q after the switch controller's write, want True", got)
	}
	if !apierrors.IsConflict(err) {
		t.Fatalf("error = %v, want a conflict, so that the Switch is reconciled again", err)
	}
	// The retry reads the Switch again and writes both.
	if _, err := r.Reconcile(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	if got := conditionStatus(api.SwitchConditionProvisioningWindowOpen); got != metav1.ConditionTrue {
		t.Errorf("ProvisioningWindowOpen = %q after the retry, want True", got)
	}
	if got := conditionStatus(api.SwitchConditionSwitchletConnected); got == "" {
		t.Error("SwitchletConnected is not set after the retry")
	}
}
