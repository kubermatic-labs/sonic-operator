// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// What push delivery left on an object is reported and never resolved by the
// manager: the finalizers say that the journals of the switch may still hold
// an operation, which only the switch knows.
var _ = Describe("A finalizer of push delivery", func() {
	BeforeEach(ensureSwitchConfigNamespace)
	It("stays with an explanation, on live and deleted objects, until the operator removes it", func() {
		const name = "slrec-leaf-a"
		Expect(k8sClient.Create(ctx, &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: api.SwitchSpec{ConfigDelivery: api.ConfigDeliverySwitchlet}})).To(Succeed())
		pc := &api.SwitchPortChannel{ObjectMeta: metav1.ObjectMeta{Name: name + "-pc10", Finalizers: []string{networkRecoveryFinalizer}, Annotations: map[string]string{"sonic.k8c.io/network-request": "{}"}}, Spec: api.SwitchPortChannelSpec{
			NetworkResourceSpec: api.NetworkResourceSpec{SwitchRef: api.NetworkSwitchReference{Name: name}, ManagementPolicy: api.NetworkManagementPolicyManage},
			Name:                "PortChannel10",
			Members:             []string{"Ethernet0", "Ethernet4"},
		}}
		vlan := &api.SwitchVLAN{ObjectMeta: metav1.ObjectMeta{Name: name + "-v10", Finalizers: []string{vlanAuthorityFinalizer}}, Spec: api.SwitchVLANSpec{SwitchRef: api.SwitchVLANReference{Name: name}, VLANID: 10,
			ManagementPolicy: api.VLANManagementPolicyManage, ReconcilePolicy: api.VLANReconcilePolicyAdditive}}
		objects := map[string]client.Object{networkRecoveryFinalizer: pc, vlanAuthorityFinalizer: vlan}
		for _, obj := range objects {
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
		}
		reconcile := func() {
			GinkgoHelper()
			_, err := (&SwitchConfigReconciler{Client: k8sClient, APIReader: k8sClient}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: name}})
			Expect(err).NotTo(HaveOccurred(), "the block is reported on the object, not retried as an error")
		}
		reported := func(says string) {
			GinkgoHelper()
			for finalizer, obj := range objects {
				Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), obj)).To(Succeed())
				Expect(obj.GetFinalizers()).To(ContainElement(finalizer))
				for _, t := range []string{"Ready", "Synced"} {
					c := meta.FindStatusCondition(*readyConditions(obj), t)
					Expect(c).NotTo(BeNil(), t)
					Expect(c.Status).To(Equal(metav1.ConditionUnknown))
					Expect(c.Reason).To(BeElementOf(networkReasonSwitchletRecoveryPending, vlanReasonSwitchletAuthorityPending))
					Expect(c.Message).To(And(ContainSubstring(finalizer), ContainSubstring(says)))
				}
			}
			Expect(pc.Annotations).To(HaveKey("sonic.k8c.io/network-request"))
		}

		By("explaining it on live objects, which are delivered all the same")
		reconcile()
		reported("kubectl sonic reprovision finalizers " + name)
		sc := &api.SwitchConfig{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: name}, sc)).To(Succeed())
		Expect(sc.Spec.PortChannels).To(HaveLen(1))
		version := pc.ResourceVersion
		reconcile()
		reported("kubectl sonic reprovision finalizers " + name)
		Expect(pc.ResourceVersion).To(Equal(version))

		By("explaining it on deleted ones")
		for _, obj := range objects {
			Expect(k8sClient.Delete(ctx, obj)).To(Succeed())
		}
		reconcile()
		reported("also when the object is deleted")

		By("explaining it when the switch is gone as well")
		Expect(k8sClient.Delete(ctx, &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: name}})).To(Succeed())
		reconcile()
		reported("does not exist")

		By("letting go once the operator removed it")
		for _, obj := range objects {
			obj.SetFinalizers(nil)
			Expect(k8sClient.Update(ctx, obj)).To(Succeed())
			Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), obj))).To(BeTrue())
		}
	})
})

var _ = Describe("SwitchConfig of a switchlet switch", func() {
	BeforeEach(ensureSwitchConfigNamespace)

	It("mirrors the generations the switchlet writes", func() {
		const name = "switchlet-sc-leaf"
		sw := &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: api.SwitchSpec{
			ConfigDelivery: api.ConfigDeliverySwitchlet,
		}}
		Expect(k8sClient.Create(ctx, sw)).To(Succeed())
		vrf := &api.SwitchVRF{ObjectMeta: metav1.ObjectMeta{Name: name + "-vrfa"}, Spec: api.SwitchVRFSpec{
			NetworkResourceSpec: api.NetworkResourceSpec{SwitchRef: api.NetworkSwitchReference{Name: name}, ManagementPolicy: api.NetworkManagementPolicyManage},
			Name:                "VrfA",
		}}
		Expect(k8sClient.Create(ctx, vrf)).To(Succeed())
		r := &SwitchConfigReconciler{Client: k8sClient, APIReader: k8sClient}
		request := ctrl.Request{NamespacedName: client.ObjectKey{Name: name}}
		applied := func() *metav1.Condition {
			GinkgoHelper()
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(vrf), vrf)).To(Succeed())
			return meta.FindStatusCondition(vrf.Status.Conditions, ConditionApplied)
		}

		By("compiling the SwitchConfig without binding anything")
		_, err := r.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		sc := &api.SwitchConfig{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: name}, sc)).To(Succeed())
		Expect(sc.Spec.VRFs).To(HaveLen(1))
		Expect(sc.Status.AttemptedGeneration).To(BeZero(), "the manager attempted nothing")
		Expect(applied()).To(HaveField("Status", metav1.ConditionUnknown))
		Expect(vrf.Finalizers).NotTo(ContainElement(networkRecoveryFinalizer), "no recovery state on a switchlet switch")
		Expect(vrf.Annotations).NotTo(HaveKey("sonic.k8c.io/network-request"))
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sw), sw)).To(Succeed())
		Expect(sw.Status.SwitchConfigGeneration).To(Equal(sc.Generation))
		Expect(sw.Status.AppliedSwitchConfigGeneration).To(BeZero())

		By("the switchlet writing its status")
		sc.Status.AttemptedGeneration, sc.Status.AppliedGeneration = sc.Generation, sc.Generation
		meta.SetStatusCondition(&sc.Status.Conditions, metav1.Condition{Type: api.SwitchConfigConditionConfigured, Status: metav1.ConditionTrue, Reason: "Applied", ObservedGeneration: sc.Generation})
		Expect(k8sClient.Status().Update(ctx, sc)).To(Succeed())

		By("mirroring the applied generation into the Switch and the source objects")
		_, err = r.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sw), sw)).To(Succeed())
		Expect(sw.Status.AppliedSwitchConfigGeneration).To(Equal(sc.Generation))
		Expect(applied()).To(HaveField("Status", metav1.ConditionTrue))
		Expect(vrf.Finalizers).NotTo(ContainElement(networkRecoveryFinalizer))

		By("mirroring a generation the switchlet rolled back")
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sc), sc)).To(Succeed())
		sc.Status.FailedGeneration = sc.Generation
		Expect(k8sClient.Status().Update(ctx, sc)).To(Succeed())
		_, err = r.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(applied()).To(And(HaveField("Status", metav1.ConditionFalse), HaveField("Reason", appliedReasonRolledBack)))
	})
})
