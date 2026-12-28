// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func setPaused(name string, paused bool) {
	GinkgoHelper()
	sw := &api.Switch{}
	Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, sw)).To(Succeed())
	sw.Spec.Paused, sw.Spec.PauseReason = paused, ""
	if paused {
		sw.Spec.PauseReason = "CHG-7"
	}
	Expect(k8sClient.Update(ctx, sw)).To(Succeed())
}

var _ = Describe("Switch pause", func() {
	BeforeEach(ensureSwitchConfigNamespace)

	setup := func(name string) *SwitchConfigReconciler {
		GinkgoHelper()
		Expect(k8sClient.Create(ctx, &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: name}})).To(Succeed())
		return &SwitchConfigReconciler{Client: k8sClient, APIReader: k8sClient}
	}
	addVRF := func(sw, vrf string) *api.SwitchVRF {
		GinkgoHelper()
		obj := &api.SwitchVRF{ObjectMeta: metav1.ObjectMeta{Name: sw + "-" + strings.ToLower(vrf)}, Spec: api.SwitchVRFSpec{
			NetworkResourceSpec: api.NetworkResourceSpec{SwitchRef: api.NetworkSwitchReference{Name: sw}, ManagementPolicy: api.NetworkManagementPolicyManage},
			Name:                vrf,
		}}
		Expect(k8sClient.Create(ctx, obj)).To(Succeed())
		return obj
	}
	reconcile := func(r *SwitchConfigReconciler, name string) {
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
	condition := func(obj client.Object, typ string) *metav1.Condition {
		GinkgoHelper()
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), obj)).To(Succeed())
		return meta.FindStatusCondition(*compileSourceConditions(obj), typ)
	}
	compiled := func(name string) *metav1.Condition {
		GinkgoHelper()
		sw := &api.Switch{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, sw)).To(Succeed())
		return meta.FindStatusCondition(sw.Status.Conditions, ConditionCompiled)
	}

	It("holds a change and a deletion while the switch is paused, and writes them once after the resume", func() {
		const name = "pause-leaf-a"
		r := setup(name)
		addVRF(name, "VrfA")
		gone := addVRF(name, "VrfB")
		reconcile(r, name)
		sc := switchConfig(name)
		Expect(sc.Spec.VRFs).To(HaveLen(2))
		setPaused(name, true)

		By("holding a new object")
		added := addVRF(name, "VrfC")
		reconcile(r, name)
		reconcile(r, name)
		Expect(switchConfig(name).Generation).To(Equal(sc.Generation))
		Expect(switchConfig(name).Spec).To(Equal(sc.Spec))
		c := compiled(name)
		Expect(c.Reason).To(Equal(api.SwitchReasonPaused))
		Expect(c.Message).To(And(ContainSubstring("keeps generation"), ContainSubstring("CHG-7")))
		Expect(condition(added, "Ready").Reason).To(Equal(api.SwitchReasonPaused))

		By("holding the generation that drops a deleted object")
		Expect(k8sClient.Delete(ctx, gone)).To(Succeed())
		reconcile(r, name)
		reconcile(r, name)
		Expect(switchConfig(name).Generation).To(Equal(sc.Generation), "the drop reached a paused switch")
		Expect(compiled(name).Reason).To(Equal(api.SwitchReasonPaused))

		By("writing one generation with both after the resume")
		setPaused(name, false)
		reconcile(r, name)
		reconcile(r, name)
		after := switchConfig(name)
		Expect(after.Generation).To(Equal(sc.Generation + 1))
		Expect(after.Spec.VRFs).To(ConsistOf(HaveField("Name", "VrfA"), HaveField("Name", "VrfC")))
		Expect(compiled(name).Reason).To(Equal(compiledReasonCompiled))
	})

	It("halts a staged rollout at the deadline on a released switch that stays paused", func() {
		const fabric = "pause-fabric"
		names := []string{"pause-roll-a", "pause-roll-b"}
		now := time.Now().Add(time.Hour)
		Expect(k8sClient.Create(ctx, &api.Fabric{ObjectMeta: metav1.ObjectMeta{Name: fabric}, Spec: api.FabricSpec{Rollout: &api.FabricRollout{BatchSize: 2, ProgressDeadlineSeconds: 60}}})).To(Succeed())
		compiler := &SwitchConfigReconciler{Client: k8sClient, APIReader: k8sClient, StagedRollout: true}
		rollout := &FabricRolloutReconciler{Client: k8sClient, Now: func() time.Time { return now }}
		step := func() *api.FabricRolloutStatus {
			GinkgoHelper()
			_, err := rollout.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: fabric}})
			Expect(err).NotTo(HaveOccurred())
			f := &api.Fabric{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Name: fabric}, f)).To(Succeed())
			return f.Status.Rollout
		}
		apply := func(name string) {
			GinkgoHelper()
			sc := switchConfig(name)
			sc.Status.AttemptedGeneration, sc.Status.AppliedGeneration = sc.Generation, sc.Generation
			for _, t := range []string{api.SwitchConfigConditionConfigured, api.SwitchConfigConditionRunning, api.SwitchConfigConditionPersisted} {
				meta.SetStatusCondition(&sc.Status.Conditions, metav1.Condition{Type: t, Status: metav1.ConditionTrue, Reason: "Applied", ObservedGeneration: sc.Generation})
			}
			Expect(k8sClient.Status().Update(ctx, sc)).To(Succeed())
		}
		for _, n := range names {
			Expect(k8sClient.Create(ctx, &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: n, Labels: map[string]string{api.FabricLabel: fabric}}})).To(Succeed())
			addVRF(n, "VrfA")
			reconcile(compiler, n)
			apply(n)
		}
		step()
		setPaused(names[0], true)
		for _, n := range names {
			addVRF(n, "VrfB")
			reconcile(compiler, n)
		}
		before := switchConfig(names[0]).Generation

		By("releasing both switches; the paused one keeps its revision pending")
		st := step()
		Expect(releaseNames(st.Batch)).To(ConsistOf(names[0], names[1]))
		for _, n := range names {
			reconcile(compiler, n)
		}
		Expect(switchConfig(names[0]).Generation).To(Equal(before), "the compiler wrote a released revision for a paused switch")
		sw := &api.Switch{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: names[0]}, sw)).To(Succeed())
		Expect(sw.Status.PendingSwitchConfig).NotTo(BeNil(), "the held revision must stay pending for the rollout")
		Expect(meta.FindStatusCondition(sw.Status.Conditions, ConditionCompiled).Reason).To(Equal(api.SwitchReasonPaused))
		apply(names[1])
		st = step()
		Expect(st.Message).To(ContainSubstring("paused by spec.paused"))

		By("halting at the progress deadline, naming the paused switch")
		now = now.Add(2 * time.Minute)
		st = step()
		Expect(st.Phase).To(Equal(api.FabricRolloutPaused))
		Expect(st.Reason).To(Equal(api.FabricRolloutReasonDeadlineExceeded))
		Expect(st.Stalled).To(ContainElement(names[0]))
		Expect(st.Message).To(ContainSubstring("Paused by spec.paused: " + names[0]))

		By("writing the released revision once the switch is resumed")
		setPaused(names[0], false)
		reconcile(compiler, names[0])
		Expect(switchConfig(names[0]).Generation).To(BeNumerically(">", before))
	})
})

func TestPausedCondition(t *testing.T) {
	t.Parallel()
	sw := &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: "leaf", Generation: 3}}
	setPausedCondition(sw)
	if len(sw.Status.Conditions) != 0 {
		t.Fatalf("a switch that was never paused got %+v", sw.Status.Conditions)
	}
	sw.Spec.Paused, sw.Spec.PauseReason = true, "CHG-9"
	setPausedCondition(sw)
	c := meta.FindStatusCondition(sw.Status.Conditions, api.SwitchConditionPaused)
	if c == nil || c.Status != metav1.ConditionTrue || c.Reason != api.SwitchReasonPaused || !strings.Contains(c.Message, "CHG-9") || !strings.Contains(c.Message, "kubectl patch switch leaf") {
		t.Fatalf("Paused: %+v", c)
	}
	sw.Spec.Paused = false
	setPausedCondition(sw)
	if c := meta.FindStatusCondition(sw.Status.Conditions, api.SwitchConditionPaused); c == nil || c.Status != metav1.ConditionFalse || c.Reason != api.SwitchReasonNotPaused {
		t.Fatalf("Paused after the resume: %+v", c)
	}
}

// The pause is read at the time of the write. A Switch that is gone holds
// nothing, and one that cannot be read holds everything.
func TestPausedNow(t *testing.T) {
	t.Parallel()
	s := runtime.NewScheme()
	if err := api.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	sw := &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: "leaf-1"}, Spec: api.SwitchSpec{Paused: true, PauseReason: "CHG-1"}}
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(sw).Build()
	err := pausedNow(t.Context(), c, "leaf-1")
	if message, held := switchPaused(fmt.Errorf("wrapped: %w", err)); !held || !strings.Contains(message, "spec.paused") || !strings.Contains(message, "CHG-1") {
		t.Fatalf("%t %q", held, message)
	}
	sw.Spec.Paused = false
	if err := c.Update(t.Context(), sw); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"leaf-1", "gone"} {
		if err := pausedNow(t.Context(), c, name); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	down := interceptor.NewClient(c, interceptor.Funcs{Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
		return errors.New("apiserver down")
	}})
	err = pausedNow(t.Context(), down, "leaf-1")
	if _, held := switchPaused(err); err == nil || held {
		t.Fatalf("an unreadable Switch: %v", err)
	}
}
