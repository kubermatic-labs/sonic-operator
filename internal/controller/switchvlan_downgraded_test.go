// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

// A switchlet that does not report the capability applies every VLAN as
// Additive. A SwitchVLAN that asks for more says so in its Downgraded condition, naming the switch, for as long as
// that holds, and an unchanged one is not written again (#222).
func TestSwitchVLANDowngradedOnASwitchletSwitch(t *testing.T) {
	enableSwitchletDelivery(t, true)
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = api.AddToScheme(scheme)
	sw := &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: "leaf-7", UID: "leaf-7-uid", Generation: 1}, Spec: api.SwitchSpec{ConfigDelivery: api.ConfigDeliverySwitchlet}}
	vlan := &api.SwitchVLAN{ObjectMeta: metav1.ObjectMeta{Name: "v100", UID: "v100-uid", Generation: 1}, Spec: api.SwitchVLANSpec{
		SwitchRef: api.SwitchVLANReference{Name: sw.Name}, VLANID: 100, ManagementPolicy: api.VLANManagementPolicyManage,
		ReconcilePolicy: api.VLANReconcilePolicyOwned, DeletionPolicy: api.VLANDeletionPolicyDelete,
	}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(sw, vlan, &api.SwitchConfig{}).WithObjects(sw, vlan).Build()
	r := &SwitchConfigReconciler{Client: c, APIReader: c}

	reconcile := func(r *SwitchConfigReconciler) *api.SwitchVLAN {
		t.Helper()
		if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sw)}); err != nil {
			t.Fatal(err)
		}
		got := &api.SwitchVLAN{}
		if err := c.Get(t.Context(), client.ObjectKeyFromObject(vlan), got); err != nil {
			t.Fatal(err)
		}
		return got
	}
	setVLAN := func(management api.VLANManagementPolicy, policy api.VLANReconcilePolicy, deletion api.VLANDeletionPolicy) {
		t.Helper()
		v := &api.SwitchVLAN{}
		if err := c.Get(t.Context(), client.ObjectKeyFromObject(vlan), v); err != nil {
			t.Fatal(err)
		}
		v.Spec.ManagementPolicy, v.Spec.ReconcilePolicy, v.Spec.DeletionPolicy = management, policy, deletion
		if err := c.Update(t.Context(), v); err != nil {
			t.Fatal(err)
		}
	}
	expect := func(v *api.SwitchVLAN, want ...string) {
		t.Helper()
		cond := meta.FindStatusCondition(v.Status.Conditions, "Downgraded")
		if len(want) == 0 {
			if cond != nil {
				t.Fatalf("Downgraded is set on %s/%s/%s: %+v", v.Spec.ManagementPolicy, v.Spec.ReconcilePolicy, v.Spec.DeletionPolicy, cond)
			}
			return
		}
		if cond == nil || cond.Status != metav1.ConditionTrue || cond.Reason != "SwitchletAdditive" || cond.ObservedGeneration != v.Generation {
			t.Fatalf("Downgraded = %+v, conditions %+v", cond, v.Status.Conditions)
		}
		for _, s := range want {
			if !strings.Contains(cond.Message, s) {
				t.Fatalf("message %q does not contain %q", cond.Message, s)
			}
		}
	}

	first := reconcile(r)
	expect(first, "Switch leaf-7 ", "reconcilePolicy Owned", "deletionPolicy Delete", "VLAN 100")
	if again := reconcile(r); again.ResourceVersion != first.ResourceVersion {
		t.Fatal("an unchanged SwitchVLAN was written again")
	}
	// Reported also while the compiler rejects the SwitchConfig.
	expect(reconcile(&SwitchConfigReconciler{Client: c, APIReader: c, SizeBudget: 1}), "Switch leaf-7 ")

	manage, owned := api.VLANManagementPolicyManage, api.VLANReconcilePolicyOwned
	setVLAN(manage, owned, api.VLANDeletionPolicyOrphan)
	orphan := reconcile(r)
	expect(orphan, "Switch leaf-7 ", "reconcilePolicy Owned")
	if m := meta.FindStatusCondition(orphan.Status.Conditions, "Downgraded").Message; strings.Contains(m, "deletionPolicy") {
		t.Fatalf("Orphan is honoured, but the message says %q", m)
	}
	setVLAN(manage, api.VLANReconcilePolicyAdditive, api.VLANDeletionPolicyDelete)
	expect(reconcile(r))
	setVLAN(api.VLANManagementPolicyObserve, owned, api.VLANDeletionPolicyDelete)
	expect(reconcile(r))
	setVLAN(manage, api.VLANReconcilePolicyAuthoritative, api.VLANDeletionPolicyDelete)
	expect(reconcile(r))

	setVLAN(manage, owned, api.VLANDeletionPolicyDelete)
	expect(reconcile(r), "Switch leaf-7 ")
	// The switchlet reports that it does both, then it is downgraded.
	report := func(capabilities ...string) {
		t.Helper()
		sc := &api.SwitchConfig{}
		if err := c.Get(t.Context(), client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: sw.Name}, sc); err != nil {
			t.Fatal(err)
		}
		sc.Status.Driver = &api.SwitchConfigDriverStatus{Name: "sonic", Version: "test", Capabilities: capabilities}
		if err := c.Status().Update(t.Context(), sc); err != nil {
			t.Fatal(err)
		}
	}
	report(api.SwitchConfigCapabilityVLANOwnership, api.SwitchConfigCapabilityVLANDeletion)
	expect(reconcile(r))
	report("vlans")
	expect(reconcile(r), "Switch leaf-7 ", "deletionPolicy Delete")
	current := &api.Switch{}
	if err := c.Get(t.Context(), client.ObjectKeyFromObject(sw), current); err != nil {
		t.Fatal(err)
	}
	current.Spec.ConfigDelivery = api.ConfigDeliveryPush
	if err := c.Update(t.Context(), current); err != nil {
		t.Fatal(err)
	}
	expect(reconcile(r))
}
