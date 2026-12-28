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
	"k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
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

// watchClient is k8sClient as the interceptor needs it.
func watchClient() client.WithWatch {
	GinkgoHelper()
	c, err := client.NewWithWatch(cfg, client.Options{Scheme: scheme.Scheme})
	Expect(err).NotTo(HaveOccurred())
	return c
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

	It("carries the pause to the SwitchConfig without a new generation, and the resume with the newest one", func() {
		const name = "pause-carry-a"
		r := setup(name)
		addVRF(name, "VrfA")
		reconcile(r, name)
		sc := switchConfig(name)
		Expect(sc.Annotations).NotTo(HaveKey(api.SwitchConfigAnnotationPaused))
		sc.Status.AppliedGeneration, sc.Status.AttemptedGeneration = sc.Generation, sc.Generation
		sc.Status.Driver = &api.SwitchConfigDriverStatus{Name: "sonic-community", Capabilities: []string{api.SwitchConfigCapabilityPause}}
		Expect(k8sClient.Status().Update(ctx, sc)).To(Succeed())
		reconcile(r, name)

		By("marking a paused switch and changing nothing else")
		setPaused(name, true)
		added := addVRF(name, "VrfB")
		reconcile(r, name)
		held := switchConfig(name)
		Expect(held.Annotations).To(And(HaveKeyWithValue(api.SwitchConfigAnnotationPaused, "true"), HaveKeyWithValue(api.SwitchConfigAnnotationPauseReason, "CHG-7")))
		Expect(held.Generation).To(Equal(sc.Generation))
		Expect(held.Spec).To(Equal(sc.Spec), "the pause carried held configuration to the switch")
		Expect(held.Status).To(Equal(sc.Status))
		Expect(compiled(name).Reason).To(Equal(api.SwitchReasonPaused))
		sw := &api.Switch{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, sw)).To(Succeed())
		Expect(sw.Status.SwitchConfigGeneration).To(Equal(sw.Status.AppliedSwitchConfigGeneration))
		reconcile(r, name)
		Expect(switchConfig(name).ResourceVersion).To(Equal(held.ResourceVersion), "a marked SwitchConfig is written again")

		By("resuming and writing the held change in one write")
		var writes []string
		r.Client = interceptor.NewClient(watchClient(), interceptor.Funcs{
			Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				if next, ok := obj.(*api.SwitchConfig); ok {
					writes = append(writes, fmt.Sprintf("update paused=%t vrfs=%d", api.SwitchConfigPaused(next), len(next.Spec.VRFs)))
				}
				return c.Update(ctx, obj, opts...)
			},
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if _, ok := obj.(*api.SwitchConfig); ok {
					writes = append(writes, "patch")
				}
				return c.Patch(ctx, obj, patch, opts...)
			},
		})
		setPaused(name, false)
		reconcile(r, name)
		Expect(writes).To(Equal([]string{"update paused=false vrfs=2"}))
		after := switchConfig(name)
		Expect(after.Generation).To(Equal(sc.Generation + 1))
		Expect(after.Annotations).NotTo(Or(HaveKey(api.SwitchConfigAnnotationPaused), HaveKey(api.SwitchConfigAnnotationPauseReason)))

		By("resuming with nothing held")
		Expect(added.Name).NotTo(BeEmpty())
		r.Client = k8sClient
		setPaused(name, true)
		reconcile(r, name)
		Expect(api.SwitchConfigPaused(switchConfig(name))).To(BeTrue())
		setPaused(name, false)
		reconcile(r, name)
		Expect(api.SwitchConfigPaused(switchConfig(name))).To(BeFalse())
		Expect(switchConfig(name).Generation).To(Equal(after.Generation))
	})

	It("carries the pause and the resume when the compiler cannot write the SwitchConfig", func() {
		const name = "pause-carry-b"
		r := setup(name)
		addVRF(name, "VrfA")
		reconcile(r, name)
		gen := switchConfig(name).Generation
		addVRF(name, "VrfB")
		r.SizeBudget = 1
		for _, paused := range []bool{true, false} {
			setPaused(name, paused)
			reconcile(r, name)
			Expect(compiled(name).Reason).To(Equal(compiledReasonTooLarge))
			Expect(api.SwitchConfigPaused(switchConfig(name))).To(Equal(paused))
			Expect(switchConfig(name).Generation).To(Equal(gen))
		}
	})

	It("does not take the pause off on the word of an old cache", func() {
		const name = "pause-carry-c"
		r := setup(name)
		addVRF(name, "VrfA")
		reconcile(r, name)
		old := &api.Switch{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, old)).To(Succeed())
		setPaused(name, true)
		reconcile(r, name)
		r.Client = interceptor.NewClient(watchClient(), interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if sw, ok := obj.(*api.Switch); ok {
				old.DeepCopyInto(sw)
				return nil
			}
			return c.Get(ctx, key, obj, opts...)
		}})
		_, _ = r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: name}})
		Expect(api.SwitchConfigPaused(switchConfig(name))).To(BeTrue())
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
	setPausedCondition(sw, "")
	if len(sw.Status.Conditions) != 0 {
		t.Fatalf("a switch that was never paused got %+v", sw.Status.Conditions)
	}
	sw.Spec.Paused, sw.Spec.PauseReason = true, "CHG-9"
	setPausedCondition(sw, "E.")
	c := meta.FindStatusCondition(sw.Status.Conditions, api.SwitchConditionPaused)
	if c == nil || c.Status != metav1.ConditionTrue || c.Reason != api.SwitchReasonPaused || !strings.Contains(c.Message, "CHG-9") || !strings.Contains(c.Message, "kubectl patch switch leaf") {
		t.Fatalf("Paused: %+v", c)
	}
	sw.Spec.Paused = false
	setPausedCondition(sw, "")
	if c := meta.FindStatusCondition(sw.Status.Conditions, api.SwitchConditionPaused); c == nil || c.Status != metav1.ConditionFalse || c.Reason != api.SwitchReasonNotPaused {
		t.Fatalf("Paused after the resume: %+v", c)
	}
}

// The Paused condition says whether the switchlet enforces the pause, and names
// a switchlet that does not.
func TestPauseEnforcement(t *testing.T) {
	t.Parallel()
	config := func(paused bool, capabilities ...string) *api.SwitchConfig {
		sc := &api.SwitchConfig{Status: api.SwitchConfigStatus{Driver: &api.SwitchConfigDriverStatus{Version: "v0.2.0-beta.1", Capabilities: capabilities}}}
		pauseMark{paused: paused}.annotate(sc)
		return sc
	}
	silent := config(true)
	silent.Status.Driver = nil
	enforced, old, late := config(true, "vrf", api.SwitchConfigCapabilityPause), config(true, "vrf"), config(false, api.SwitchConfigCapabilityPause)
	for want, sc := range map[string]*api.SwitchConfig{
		"The switchlet enforces the pause":                                 enforced,
		"NOT enforced by the switch: its switchlet (version v0.2.0-beta.1": old,
		"does not carry the pause yet":                                     late,
		"has no SwitchConfig":                                              nil,
		"has not reported":                                                 silent,
	} {
		if got := pauseEnforcement(sc); !strings.Contains(got, want) {
			t.Errorf("want %q in %q", want, got)
		}
	}
	if !pauseEnforcementChanged.Update(event.UpdateEvent{ObjectOld: late, ObjectNew: enforced}) || pauseEnforcementChanged.Update(event.UpdateEvent{ObjectOld: old, ObjectNew: old}) {
		t.Error("the Switch is not reconciled exactly when the enforcement changes")
	}
	s := runtime.NewScheme()
	if err := api.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	// The SwitchConfig of the current provisioning generation counts.
	old.Namespace, old.Name = api.SwitchConfigNamespace, "leaf-g2"
	enforced.Namespace, enforced.Name = api.SwitchConfigNamespace, "leaf"
	r := &SwitchReconciler{Client: fake.NewClientBuilder().WithScheme(s).WithObjects(old, enforced).Build()}
	sw := &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: "leaf"}, Spec: api.SwitchSpec{ProvisioningGeneration: 2, Paused: true, PauseReason: strings.Repeat("x", 256)}}
	r.reportPause(t.Context(), sw)
	if c := meta.FindStatusCondition(sw.Status.Conditions, api.SwitchConditionPaused); c == nil || !strings.HasSuffix(c.Message, "Upgrade the switchlet") {
		t.Errorf("Paused: %+v", c)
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
