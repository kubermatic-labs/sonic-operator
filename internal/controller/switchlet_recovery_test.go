// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var _ = Describe("SwitchConfig of a switchlet switch", func() {
	BeforeEach(ensureSwitchConfigNamespace)

	It("mirrors the generations the switchlet writes", func() {
		const name = "switchlet-sc-leaf"
		sw := &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: api.SwitchSpec{}}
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
		Expect(vrf.Finalizers).To(BeEmpty())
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
		Expect(vrf.Finalizers).To(BeEmpty())

		By("mirroring a generation the switchlet rolled back")
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sc), sc)).To(Succeed())
		sc.Status.FailedGeneration = sc.Generation
		Expect(k8sClient.Status().Update(ctx, sc)).To(Succeed())
		_, err = r.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(applied()).To(And(HaveField("Status", metav1.ConditionFalse), HaveField("Reason", appliedReasonRolledBack)))
	})
})
