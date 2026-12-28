// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	agentclient "github.com/kubermatic-labs/sonic-operator/internal/agent/agent_client/client"
	switchutil "github.com/kubermatic-labs/sonic-operator/internal/switch_util"
)

// An upgrade never changes how an existing Switch is delivered: a Switch that
// an earlier manager handled was delivered by push, whether its object was
// touched by a replace since or not. Only a Switch no manager handled gets
// the new default.
func TestConfigDeliveryIsDeclaredOnce(t *testing.T) {
	for _, tc := range []struct {
		name string
		off  bool
		sw   api.Switch
		want api.ConfigDelivery
	}{
		{name: "new", want: api.ConfigDeliverySwitchlet},
		{name: "new, enrollment opened its window first", want: api.ConfigDeliverySwitchlet,
			sw: api.Switch{Status: api.SwitchStatus{Enrollment: &api.SwitchEnrollmentStatus{ProvisioningGeneration: 1}}}},
		{name: "of an earlier release", want: api.ConfigDeliveryPush,
			sw: api.Switch{ObjectMeta: metav1.ObjectMeta{Finalizers: []string{api.SwitchFinalizer}}, Status: api.SwitchStatus{State: api.SwitchStateReady}}},
		{name: "of an earlier release, without its status", want: api.ConfigDeliveryPush,
			sw: api.Switch{ObjectMeta: metav1.ObjectMeta{Finalizers: []string{api.SwitchFinalizer}}}},
		{name: "of an earlier release, replaced without its finalizer", want: api.ConfigDeliveryPush,
			sw: api.Switch{Status: api.SwitchStatus{State: api.SwitchStateFailed}}},
		{name: "a switchlet, the field was removed", want: api.ConfigDeliverySwitchlet,
			sw: api.Switch{Status: api.SwitchStatus{State: api.SwitchStateReady, ConfigDelivery: api.ConfigDeliverySwitchlet}}},
		{name: "explicit push", want: api.ConfigDeliveryPush, sw: api.Switch{Spec: api.SwitchSpec{ConfigDelivery: api.ConfigDeliveryPush}}},
		{name: "explicit switchlet of an earlier release", want: api.ConfigDeliverySwitchlet,
			sw: api.Switch{ObjectMeta: metav1.ObjectMeta{Finalizers: []string{api.SwitchFinalizer}}, Spec: api.SwitchSpec{ConfigDelivery: api.ConfigDeliverySwitchlet}}},
		{name: "new, without switchlet delivery", off: true, want: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			enableSwitchletDelivery(t, !tc.off)
			s := tc.sw
			s.Name, s.UID = "leaf", "switch-uid"
			c, r := deliveryReconciler(t, &s)
			got := &api.Switch{}
			for range 2 {
				if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(&s)}); err != nil {
					t.Fatal(err)
				}
				if err := c.Get(t.Context(), client.ObjectKeyFromObject(&s), got); err != nil {
					t.Fatal(err)
				}
				// Never the finalizer of a manager without its decision.
				if got.Spec.ConfigDelivery != tc.want || len(got.Finalizers) != 1 {
					t.Fatalf("configDelivery %q, want %q; finalizers %v", got.Spec.ConfigDelivery, tc.want, got.Finalizers)
				}
			}
			push := tc.want != api.ConfigDeliverySwitchlet
			condition := meta.FindStatusCondition(got.Status.Conditions, api.SwitchConditionDeliverySupported)
			if push != (condition != nil && condition.Reason == reasonPushDeprecated) || push != (got.Status.ConfigDelivery == api.ConfigDeliveryPush) {
				t.Errorf("push %v, but status %q, condition %+v", push, got.Status.ConfigDelivery, condition)
			}
		})
	}
}

// Until the field is set, nothing dials the switch: a new one is about to
// become a switchlet.
func TestSwitchWithoutDeclaredDeliveryIsNotDialed(t *testing.T) {
	enableSwitchletDelivery(t, true)
	s := &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: "leaf", UID: "undeclared"}, Spec: api.SwitchSpec{Management: api.Management{Host: "192.0.2.1", Port: "50051"}}}
	if _, err := switchutil.NewAgentClientForSwitch(t.Context(), s); err != switchutil.ErrDeliveryNotDeclared {
		t.Errorf("NewAgentClientForSwitch: %v", err)
	}
	if _, err := switchutil.SharedAgentClientForSwitch(t.Context(), s); err != switchutil.ErrDeliveryNotDeclared {
		t.Errorf("SharedAgentClientForSwitch: %v", err)
	}
}

func TestPushDeliveryIsWarnedAboutOnce(t *testing.T) {
	enableSwitchletDelivery(t, true)
	s := &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: "leaf", UID: "switch-uid", Finalizers: []string{api.SwitchFinalizer}}, Spec: api.SwitchSpec{ConfigDelivery: api.ConfigDeliveryPush}}
	c, r := deliveryReconciler(t, s)
	recorder := events.NewFakeRecorder(10)
	r.Recorder = recorder
	pass := func() {
		t.Helper()
		if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(s)}); err != nil {
			t.Fatal(err)
		}
	}
	pass()
	pass()
	if n := len(recorder.Events); n != 1 {
		t.Fatalf("%d events for a push switch, want 1", n)
	}
	if err := c.Get(t.Context(), client.ObjectKeyFromObject(s), s); err != nil {
		t.Fatal(err)
	}
	s.Spec.ConfigDelivery = api.ConfigDeliverySwitchlet
	if err := c.Update(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	pass()
	pass()
	if n := len(recorder.Events); n != 2 {
		t.Fatalf("%d events after the switch stopped being delivered by push, want 2", n)
	}
	if err := c.Get(t.Context(), client.ObjectKeyFromObject(s), s); err != nil {
		t.Fatal(err)
	}
	if meta.FindStatusCondition(s.Status.Conditions, api.SwitchConditionDeliverySupported) != nil {
		t.Error("the warning about push stays on a switchlet switch")
	}
}

func deliveryReconciler(t *testing.T, s *api.Switch) (client.Client, *SwitchReconciler) {
	t.Helper()
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = api.AddToScheme(scheme)
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(s).WithObjects(s).Build()
	return c, &SwitchReconciler{Client: c, Scheme: scheme, APIReader: c, Now: func() time.Time { return time.Unix(1000, 0) },
		NewAgentClient: func(context.Context, *api.Switch) (agentclient.SwitchAgentClient, error) {
			return nil, context.DeadlineExceeded
		}}
}

// The API server must not fill the field: a default would also apply to the
// Switches stored without it, all of them configured by push.
var _ = Describe("Switch.spec.configDelivery", func() {
	It("has no default in the CRD", func(ctx SpecContext) {
		s := &api.Switch{ObjectMeta: metav1.ObjectMeta{GenerateName: "no-delivery-"}, Spec: api.SwitchSpec{MacAddress: "02:00:00:00:00:01"}}
		Expect(k8sClient.Create(ctx, s)).To(Succeed())
		DeferCleanup(func(ctx SpecContext) { Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, s))).To(Succeed()) })
		raw := &unstructured.Unstructured{}
		raw.SetGroupVersionKind(api.GroupVersion.WithKind("Switch"))
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(s), raw)).To(Succeed())
		_, found, err := unstructured.NestedFieldNoCopy(raw.Object, "spec", "configDelivery")
		Expect(err).NotTo(HaveOccurred())
		Expect(found).To(BeFalse())
	})
})
