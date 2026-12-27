// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"errors"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	switchUtil "github.com/kubermatic-labs/sonic-operator/internal/switch_util"
)

// failingSwitchConfigUpdates is a manager that stops after it wrote the
// switch's Secret and before it wrote the SwitchConfig.
type failingSwitchConfigUpdates struct{ client.Client }

func (c failingSwitchConfigUpdates) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	if _, ok := obj.(*api.SwitchConfig); ok {
		return errors.New("stopped")
	}
	return c.Client.Update(ctx, obj, opts...)
}

var _ = Describe("SwitchConfig secret revision", func() {
	BeforeEach(func() {
		ensureSwitchConfigNamespace()
		before := switchUtil.SwitchletDeliveryEnabled()
		switchUtil.EnableSwitchletDelivery(true)
		DeferCleanup(func() { switchUtil.EnableSwitchletDelivery(before) })
	})

	reconciler := func() *SwitchConfigReconciler {
		return &SwitchConfigReconciler{Client: k8sClient, APIReader: k8sClient}
	}
	compile := func(r *SwitchConfigReconciler, name string) {
		GinkgoHelper()
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: name}})
		Expect(err).NotTo(HaveOccurred())
	}
	switchConfig := func(name string) *api.SwitchConfig {
		GinkgoHelper()
		sc := &api.SwitchConfig{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: name}, sc)).To(Succeed())
		return sc
	}
	getSwitch := func(name string) *api.Switch {
		GinkgoHelper()
		sw := &api.Switch{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, sw)).To(Succeed())
		return sw
	}
	community := func(name string) string {
		GinkgoHelper()
		secret := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: name}, secret)).To(Succeed())
		return string(secret.Data["snmp-community"])
	}
	rotate := func(name, value string) {
		GinkgoHelper()
		secret := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: "default", Name: name + "-snmp"}, secret)).To(Succeed())
		secret.Data["community"] = []byte(value)
		Expect(k8sClient.Update(ctx, secret)).To(Succeed())
	}
	setup := func(name string, delivery api.ConfigDelivery, labels map[string]string) {
		GinkgoHelper()
		sw := &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}, Spec: api.SwitchSpec{ConfigDelivery: delivery}}
		Expect(k8sClient.Create(ctx, sw)).To(Succeed())
		Expect(k8sClient.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name + "-snmp", Namespace: "default"},
			Data: map[string][]byte{"community": []byte("marker-1"), "unrelated": []byte("x")}})).To(Succeed())
		Expect(k8sClient.Create(ctx, &api.SwitchSystem{ObjectMeta: metav1.ObjectMeta{Name: name + "-system"}, Spec: api.SwitchSystemSpec{
			NetworkResourceSpec: api.NetworkResourceSpec{SwitchRef: api.NetworkSwitchReference{Name: name}, ManagementPolicy: api.NetworkManagementPolicyManage},
			SNMP:                &api.SystemSNMP{Location: "rack 1", CommunitySecretRef: &api.HostSecretKeyReference{Namespace: "default", Name: name + "-snmp", Key: "community"}},
		}})).To(Succeed())
	}

	It("gives a switchlet a new generation when only a referenced value changes", func() {
		const name = "secret-rev-a"
		setup(name, api.ConfigDeliverySwitchlet, nil)
		r := reconciler()
		compile(r, name)
		first := switchConfig(name)
		compile(r, name)
		Expect(switchConfig(name).Generation).To(Equal(first.Generation), "an unchanged value is no change")

		By("ignoring a change of a key that nothing refers to")
		secret := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: "default", Name: name + "-snmp"}, secret)).To(Succeed())
		secret.Data["unrelated"] = []byte("y")
		Expect(k8sClient.Update(ctx, secret)).To(Succeed())
		compile(r, name)
		Expect(switchConfig(name).Generation).To(Equal(first.Generation))

		By("changing the value")
		rotate(name, "marker-2")
		compile(r, name)
		second := switchConfig(name)
		Expect(second.Generation).To(Equal(first.Generation + 1))
		Expect(second.Spec.SecretRevision).To(Equal(first.Spec.SecretRevision + 1))
		Expect(community(name)).To(Equal("marker-2"))
		compile(r, name)
		Expect(switchConfig(name).Generation).To(Equal(second.Generation))

		By("changing it back, which is a change again")
		rotate(name, "marker-1")
		compile(r, name)
		third := switchConfig(name)
		Expect(third.Generation).To(Equal(second.Generation + 1))

		By("publishing no value")
		data, err := json.Marshal([]any{third, getSwitch(name)})
		Expect(err).NotTo(HaveOccurred())
		Expect(string(data)).NotTo(ContainSubstring("marker"))
	})

	It("does not lose a change when the manager stops between the Secret and the SwitchConfig", func() {
		const name = "secret-rev-b"
		setup(name, api.ConfigDeliverySwitchlet, nil)
		compile(reconciler(), name)
		first := switchConfig(name)

		rotate(name, "marker-2")
		stopping := &SwitchConfigReconciler{Client: failingSwitchConfigUpdates{k8sClient}, APIReader: k8sClient}
		_, err := stopping.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: name}})
		Expect(err).To(HaveOccurred())
		Expect(community(name)).To(Equal("marker-2"))
		Expect(switchConfig(name).Generation).To(Equal(first.Generation))

		compile(reconciler(), name)
		Expect(switchConfig(name).Generation).To(Equal(first.Generation + 1))
	})

	It("holds a changed value while the switch is paused", func() {
		const name = "secret-rev-c"
		setup(name, api.ConfigDeliverySwitchlet, nil)
		r := reconciler()
		compile(r, name)
		first := switchConfig(name)
		setPaused(name, true)
		rotate(name, "marker-2")
		compile(r, name)
		compile(r, name)
		Expect(switchConfig(name).Generation).To(Equal(first.Generation))
		Expect(community(name)).To(Equal("marker-1"), "the held value must not be readable by the switch yet")
		setPaused(name, false)
		compile(r, name)
		Expect(switchConfig(name).Generation).To(Equal(first.Generation + 1))
		Expect(community(name)).To(Equal("marker-2"))
	})

	It("stages a changed value through the Fabric's rollout", func() {
		const name, fabricName = "secret-rev-d", "secret-rev-fabric"
		fabric := &api.Fabric{ObjectMeta: metav1.ObjectMeta{Name: fabricName}, Spec: api.FabricSpec{Rollout: &api.FabricRollout{}}}
		Expect(k8sClient.Create(ctx, fabric)).To(Succeed())
		setup(name, api.ConfigDeliverySwitchlet, map[string]string{api.FabricLabel: fabricName})
		r := &SwitchConfigReconciler{Client: k8sClient, APIReader: k8sClient, StagedRollout: true}
		compile(r, name)
		first := switchConfig(name)

		By("holding the value and recording one stable pending revision")
		rotate(name, "marker-2")
		compile(r, name)
		pending := getSwitch(name).Status.PendingSwitchConfig
		Expect(pending).NotTo(BeNil())
		compile(r, name)
		Expect(getSwitch(name).Status.PendingSwitchConfig.Revision).To(Equal(pending.Revision))
		Expect(switchConfig(name).Generation).To(Equal(first.Generation))
		Expect(community(name)).To(Equal("marker-1"))

		By("dropping the pending revision when the value is changed back")
		rotate(name, "marker-1")
		compile(r, name)
		Expect(getSwitch(name).Status.PendingSwitchConfig).To(BeNil())
		Expect(switchConfig(name).Generation).To(Equal(first.Generation))

		By("writing it once the rollout releases it")
		rotate(name, "marker-2")
		compile(r, name)
		pending = getSwitch(name).Status.PendingSwitchConfig
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(fabric), fabric)).To(Succeed())
		fabric.Status.Rollout = &api.FabricRolloutStatus{Phase: api.FabricRolloutProgressing, BatchNumber: 1,
			Batch: []api.FabricRolloutRelease{{Switch: name, Revision: pending.Revision}}}
		Expect(k8sClient.Status().Update(ctx, fabric)).To(Succeed())
		compile(r, name)
		Expect(switchConfig(name).Generation).To(Equal(first.Generation + 1))
		Expect(community(name)).To(Equal("marker-2"))
		Expect(getSwitch(name).Status.PendingSwitchConfig).To(BeNil())
	})

	It("writes no new generation for push delivery, and none for an upgrade", func() {
		const name = "secret-rev-e"
		setup(name, api.ConfigDeliveryPush, nil)
		r := reconciler()
		compile(r, name)
		first := switchConfig(name)
		Expect(first.Spec.SecretRevision).To(BeZero())
		rotate(name, "marker-2")
		compile(r, name)
		Expect(switchConfig(name).Generation).To(Equal(first.Generation))
		Expect(community(name)).To(Equal("marker-2"))

		By("keeping a switchlet's generation of a compiler that recorded no revision")
		secret := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: name}, secret)).To(Succeed())
		secret.Annotations = nil
		Expect(k8sClient.Update(ctx, secret)).To(Succeed())
		sw := getSwitch(name)
		sw.Spec.ConfigDelivery = api.ConfigDeliverySwitchlet
		Expect(k8sClient.Update(ctx, sw)).To(Succeed())
		compile(r, name)
		Expect(switchConfig(name).Generation).To(Equal(first.Generation))
	})

	It("catches up with a value that changed while the switch was not treated as a switchlet", func() {
		const name = "secret-rev-f"
		setup(name, api.ConfigDeliverySwitchlet, nil)
		r := reconciler()
		compile(r, name)
		first := switchConfig(name)
		switchUtil.EnableSwitchletDelivery(false)
		rotate(name, "marker-2")
		compile(r, name)
		Expect(switchConfig(name).Generation).To(Equal(first.Generation))
		switchUtil.EnableSwitchletDelivery(true)
		compile(r, name)
		Expect(switchConfig(name).Generation).To(Equal(first.Generation + 1))
	})
})
