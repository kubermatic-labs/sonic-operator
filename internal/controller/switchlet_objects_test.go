// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlconfig "sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/event"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	agentclient "github.com/kubermatic-labs/sonic-operator/internal/agent/agent_client/client"
	switchutil "github.com/kubermatic-labs/sonic-operator/internal/switch_util"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet"
)

// The object that a rollback names is found by the source the switchlet
// gives its entry: every entry of a full SwitchConfig must lead back to one.
func TestSwitchletEntriesNameTheirObject(t *testing.T) {
	sources := slices.DeleteFunc(leafFixture().sources, func(s compileSource) bool {
		return s.Kind == compileKindBreakout // refused as a whole, without an entry
	})
	compiled := compileSwitchConfig(1, sources, fixtureResolver)
	d, err := switchlet.Translate(&api.SwitchConfig{ObjectMeta: metav1.ObjectMeta{Name: "leaf1", UID: "sc", Generation: 1}, Spec: compiled.Spec}, 0,
		&switchlet.SecretValues{Values: compiled.Secret, Version: "1"})
	if err != nil {
		t.Fatal(err)
	}
	named := map[string]bool{}
	for _, e := range d.Entries {
		id, detail := failedSource("Generation 1 was rolled back and is not attempted again until the SwitchConfig changes: apply failed: "+e.Source+" failed: no such key", sources, compiled)
		if id == "" || named[id] || detail != e.Source+" failed: no such key" {
			t.Errorf("entry %s: object %q, detail %q", e.Source, id, detail)
		}
		named[id] = true
	}
	if len(named) < 15 {
		t.Fatalf("only %d entries", len(named))
	}
}

func TestFailedSource(t *testing.T) {
	manage := (&compileFixture{switchName: "leaf"}).common(api.NetworkManagementPolicyManage)
	sources := []compileSource{
		{Kind: "VRF", Obj: &api.SwitchVRF{ObjectMeta: om("vrf-a"), Spec: api.SwitchVRFSpec{NetworkResourceSpec: manage, Name: "VrfA"}}},
		{Kind: "VRF", Obj: &api.SwitchVRF{ObjectMeta: om("vrf-ab"), Spec: api.SwitchVRFSpec{NetworkResourceSpec: manage, Name: "VrfAB"}}},
		{Kind: compileKindVLAN, Obj: &api.SwitchVLAN{ObjectMeta: om("v10"), Spec: api.SwitchVLANSpec{VLANID: 10}}},
		{Kind: compileKindVLAN, Obj: &api.SwitchVLAN{ObjectMeta: om("v10-left-out"), Spec: api.SwitchVLANSpec{VLANID: 10}}},
	}
	for _, s := range sources {
		s.Obj.SetUID(types.UID("uid-" + s.Obj.GetName()))
	}
	result := compileResult{Outcomes: map[string]compileOutcome{"VRF/vrf-a": compiledOutcome(), "VRF/vrf-ab": compiledOutcome(), "VLAN/v10": compiledOutcome()}}
	const prefix = "Generation 7 was rolled back and is not attempted again until the SwitchConfig changes: "
	for message, want := range map[string]string{
		"apply failed: VRF/VrfAB failed: redis: nil":                                    "VRF/vrf-ab",
		"apply failed: VRF/VrfA refused: name is taken (and 2 more entries failed)":     "VRF/vrf-a",
		"verification failed: VLAN/10: configured, but not in effect on the switch":     "VLAN/v10",
		"verification failed at confirmation: VLAN/10: configuration not verified":      "VLAN/v10",
		"the agent stopped 3 times: apply failed: VLAN/10 failed: x":                    "VLAN/v10",
		"apply failed: out of time, the 4m0s for apply passed: VRF/VrfA failed: killed": "VRF/vrf-a",
		"apply failed: VRF/VrfB failed: x":                                              "",
		"apply failed: config save: no space left":                                      "",
		"the commit-confirm deadline passed":                                            "",
		"apply failed: SAVE failed: could not write what VRF/VrfA failed: to say":       "",
	} {
		id, detail := failedSource(prefix+message, sources, result)
		if id != want || (want != "" && !strings.HasPrefix(message[strings.Index(message, detail):], detail)) {
			t.Errorf("%s: %q (%q), want %q", message, id, detail, want)
		}
	}
}

var _ = Describe("Objects of a switchlet switch", Serial, func() {
	var (
		name      string
		sw        *api.Switch
		sc        *api.SwitchConfig
		compiler  *SwitchConfigReconciler
		noDial    func(context.Context, client.Reader, *corev1.LocalObjectReference, string) (agentclient.SwitchAgentClient, error)
		dials     atomic.Int64
		vrf, vrfB *api.SwitchVRF
	)
	newVRF := func(suffix, vrfName string, policy api.NetworkManagementPolicy) *api.SwitchVRF {
		GinkgoHelper()
		v := &api.SwitchVRF{ObjectMeta: metav1.ObjectMeta{Name: name + suffix}, Spec: api.SwitchVRFSpec{
			NetworkResourceSpec: api.NetworkResourceSpec{SwitchRef: api.NetworkSwitchReference{Name: name}, ManagementPolicy: policy}, Name: vrfName}}
		Expect(k8sClient.Create(ctx, v)).To(Succeed())
		return v
	}
	compile := func() {
		GinkgoHelper()
		_, err := compiler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: name}})
		Expect(err).NotTo(HaveOccurred())
		Expect(client.IgnoreNotFound(k8sClient.Get(ctx, client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: name}, sc))).To(Succeed())
		Expect(dials.Load()).To(BeZero())
	}
	connected := func(status metav1.ConditionStatus, reason string) {
		GinkgoHelper()
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sw), sw)).To(Succeed())
		meta.SetStatusCondition(&sw.Status.Conditions, metav1.Condition{Type: api.SwitchConditionSwitchletConnected, Status: status, Reason: reason})
		Expect(k8sClient.Status().Update(ctx, sw)).To(Succeed())
	}
	// report writes the status a switchlet writes for the current generation.
	report := func(change func(st *api.SwitchConfigStatus, gen int64)) {
		GinkgoHelper()
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sc), sc)).To(Succeed())
		change(&sc.Status, sc.Generation)
		Expect(k8sClient.Status().Update(ctx, sc)).To(Succeed())
	}
	conditions := func(st *api.SwitchConfigStatus, gen int64, status metav1.ConditionStatus, reason, message string) {
		for _, t := range []string{api.SwitchConfigConditionConfigured, api.SwitchConfigConditionRunning, api.SwitchConfigConditionPersisted} {
			meta.SetStatusCondition(&st.Conditions, metav1.Condition{Type: t, Status: status, Reason: reason, Message: message, ObservedGeneration: gen})
		}
	}
	applied := func(st *api.SwitchConfigStatus, gen int64) {
		st.AttemptedGeneration, st.AppliedGeneration = gen, gen
		conditions(st, gen, metav1.ConditionTrue, "Applied", "applied")
	}
	rolledBack := func(why string) func(*api.SwitchConfigStatus, int64) {
		return func(st *api.SwitchConfigStatus, gen int64) {
			st.AttemptedGeneration, st.FailedGeneration = gen, gen
			conditions(st, gen, metav1.ConditionFalse, api.SwitchConfigReasonRolledBack, "Generation 1 was rolled back and is not attempted again until the SwitchConfig changes: "+why)
		}
	}
	// condition reads obj again and requires that its condition t is of its
	// current generation.
	condition := func(obj client.Object, t string) metav1.Condition {
		GinkgoHelper()
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), obj)).To(Succeed())
		c := meta.FindStatusCondition(*readyConditions(obj), t)
		if t == ConditionApplied || t == ConditionCompiled {
			c = meta.FindStatusCondition(*compileSourceConditions(obj), t)
		}
		Expect(c).NotTo(BeNil(), t)
		Expect(c.ObservedGeneration).To(Equal(obj.GetGeneration()), t)
		return *c
	}
	be := func(status metav1.ConditionStatus, reason, message string) OmegaMatcher {
		return And(HaveField("Status", status), HaveField("Reason", reason), HaveField("Message", ContainSubstring(message)))
	}

	BeforeEach(func() {
		ensureSwitchConfigNamespace()
		setSwitchletDelivery(true)
		dials.Store(0)
		//nolint:unparam // The signature is that of NewAgentClient.
		noDial = func(context.Context, client.Reader, *corev1.LocalObjectReference, string) (agentclient.SwitchAgentClient, error) {
			dials.Add(1)
			return nil, errors.New("the manager must not dial a switchlet switch")
		}
		sw = &api.Switch{ObjectMeta: metav1.ObjectMeta{GenerateName: "swlobj-"}, Spec: api.SwitchSpec{
			Management: api.Management{Host: "192.0.2.241", Port: "50051"}, ConfigDelivery: api.ConfigDeliverySwitchlet}}
		Expect(k8sClient.Create(ctx, sw)).To(Succeed())
		name, sc = sw.Name, &api.SwitchConfig{}
		compiler = &SwitchConfigReconciler{Client: k8sClient, APIReader: k8sClient}
		connected(metav1.ConditionTrue, switchletReasonRenewing)
		vrf, vrfB = newVRF("-vrfa", "VrfA", api.NetworkManagementPolicyManage), newVRF("-vrfb", "VrfB", api.NetworkManagementPolicyManage)
		DeferCleanup(func() {
			for _, obj := range []client.Object{vrf, vrfB, sw} {
				_ = k8sClient.Delete(ctx, obj)
			}
		})
	})

	for _, deliver := range []bool{false, true} {
		It(map[bool]string{false: "are Ready once applied, without --deliver-switchconfig", true: "are Ready once applied, with --deliver-switchconfig"}[deliver], func() {
			perKind := &NetworkReconciler{Client: k8sClient, APIReader: k8sClient, Kind: "VRF", AllowNetworkConfig: true, DeliverThroughSwitchConfig: deliver, NewAgentClient: noDial}
			if deliver {
				compiler.Delivery = &SwitchConfigDelivery{Network: NetworkReconciler{Client: k8sClient, APIReader: k8sClient, AllowNetworkConfig: true, NewAgentClient: noDial}}
			}
			reconcile := func() {
				GinkgoHelper()
				result, err := perKind.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(vrf)})
				Expect(err).NotTo(HaveOccurred(), "an error is retried with backoff")
				Expect(result).To(Equal(ctrl.Result{}))
				compile()
			}
			By("reporting pending until the switchlet applied the generation, and dropping what push delivery observed")
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(vrf), vrf)).To(Succeed())
			vrf.Status = api.NetworkResourceStatus{ObservedGeneration: vrf.Generation, Exists: true, ConfigurationVerified: true, RuntimeVerified: true, PersistenceVerified: true,
				Observed: runtime.RawExtension{Raw: []byte(`{"present":true}`)}}
			meta.SetStatusCondition(&vrf.Status.Conditions, metav1.Condition{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Verified", ObservedGeneration: vrf.Generation})
			Expect(k8sClient.Status().Update(ctx, vrf)).To(Succeed())
			reconcile()
			for _, t := range []string{"Ready", "Synced", "ConfigurationReady", "RuntimeReady", "PersistenceReady"} {
				Expect(condition(vrf, t)).To(be(metav1.ConditionUnknown, appliedReasonPending, "Waiting for the switch"), t)
			}
			Expect(vrf.Status.Exists || vrf.Status.ConfigurationVerified || vrf.Status.RuntimeVerified || vrf.Status.PersistenceVerified).To(BeFalse())
			Expect(vrf.Status.Observed.Raw).To(BeEmpty())

			By("reporting it applied, without a claim about the runtime state")
			report(applied)
			reconcile()
			for _, t := range []string{"Ready", "Synced", "ConfigurationReady", "PersistenceReady"} {
				Expect(condition(vrf, t)).To(be(metav1.ConditionTrue, appliedReasonApplied, "confirmed and saved"), t)
			}
			Expect(condition(vrf, "RuntimeReady")).To(be(metav1.ConditionUnknown, objectReasonRuntimeNotReported, "does not report the runtime state"))
			Expect(vrf.Status.ObservedGeneration).To(Equal(vrf.Generation))
			Expect(vrf.Status.Exists && vrf.Status.ConfigurationVerified && vrf.Status.PersistenceVerified).To(BeTrue())
			Expect(vrf.Status.RuntimeVerified).To(BeFalse())
			Expect(vrf.Finalizers).To(BeEmpty())
			Expect(vrf.Annotations).To(BeEmpty())

			By("writing nothing more")
			version := vrf.ResourceVersion
			reconcile()
			reconcile()
			Expect(condition(vrf, "Ready").Status).To(Equal(metav1.ConditionTrue))
			Expect(vrf.ResourceVersion).To(Equal(version))
		})
	}

	It("names the object that failed a generation, and what the others were rolled back for", func() {
		compile()
		report(rolledBack("apply failed: VRF/VrfB failed: redis: connection refused"))
		compile()
		for _, t := range []string{"Ready", "Synced", ConditionApplied} {
			Expect(condition(vrfB, t)).To(be(metav1.ConditionFalse, appliedReasonRolledBack, "because this object failed: VRF/VrfB failed: redis: connection refused"), t)
			Expect(condition(vrf, t)).To(be(metav1.ConditionFalse, appliedReasonRolledBack, "because another object failed (VRF/"+vrfB.Name+"): VRF/VrfB failed: redis"), t)
		}

		By("giving the whole reason when it names no object")
		report(rolledBack("the commit-confirm deadline passed"))
		compile()
		Expect(condition(vrf, "Ready")).To(be(metav1.ConditionFalse, appliedReasonRolledBack, "the commit-confirm deadline passed"))
		Expect(vrf.Status.Exists).To(BeFalse())
	})

	It("report why the switchlet does not apply the generation", func() {
		compile()
		report(func(st *api.SwitchConfigStatus, gen int64) {
			meta.SetStatusCondition(&st.Conditions, metav1.Condition{Type: api.SwitchConfigConditionConfigured, Status: metav1.ConditionFalse, Reason: "SecretMissing", Message: "Generation 1 is not applied: no Secret", ObservedGeneration: gen})
		})
		compile()
		Expect(condition(vrf, "Ready")).To(be(metav1.ConditionFalse, "SecretMissing", "no Secret"))
		Expect(condition(vrf, ConditionApplied)).To(be(metav1.ConditionUnknown, appliedReasonPending, "SecretMissing"))

		By("not failing them for configuration of dropped objects that the switch kept")
		report(func(st *api.SwitchConfigStatus, gen int64) {
			applied(st, gen)
			meta.SetStatusCondition(&st.Conditions, metav1.Condition{Type: api.SwitchConfigConditionConfigured, Status: metav1.ConditionFalse, Reason: "DeleteBlocked", Message: "kept", ObservedGeneration: gen})
		})
		compile()
		Expect(condition(vrf, "Ready").Status).To(Equal(metav1.ConditionTrue))
	})

	It("report an object left out of the SwitchConfig, and one in Observe", func() {
		duplicate := newVRF("-dup", "VrfA", api.NetworkManagementPolicyManage)
		observe := newVRF("-obs", "VrfO", api.NetworkManagementPolicyObserve)
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, duplicate); _ = k8sClient.Delete(ctx, observe) })
		compile()
		report(applied)
		compile()
		Expect(condition(duplicate, "Ready")).To(be(metav1.ConditionFalse, compiledReasonConflict, "Not part of the switch's SwitchConfig: "))
		Expect(condition(duplicate, "Ready").Reason).To(Equal(condition(duplicate, ConditionCompiled).Reason))
		for _, t := range []string{"Ready", "Synced", "ConfigurationReady", "RuntimeReady", "PersistenceReady"} {
			Expect(condition(observe, t)).To(be(metav1.ConditionUnknown, objectReasonObserveNotReported, "neither written nor observed"), t)
		}
		Expect(observe.Status.Exists).To(BeFalse())
		Expect(observe.Status.ConfigurationVerified).To(BeFalse())
	})

	It("follow the connection of the switchlet", func() {
		compile()
		connected(metav1.ConditionFalse, switchletReasonLeaseExpired)
		compile()
		Expect(condition(vrf, "Ready")).To(be(metav1.ConditionUnknown, factsReasonNotConnected, "Waiting for the switch"))

		report(applied)
		compile()
		Expect(condition(vrf, "Ready")).To(be(metav1.ConditionUnknown, factsReasonNotConnected, "as applied. The switchlet is not connected"))
		Expect(condition(vrf, ConditionApplied).Status).To(Equal(metav1.ConditionTrue))
		Expect(vrf.Status.ConfigurationVerified).To(BeFalse())

		By("not claiming anything while a restarted manager has not seen the Lease renewed")
		connected(metav1.ConditionUnknown, switchletReasonObserving)
		compile()
		Expect(condition(vrf, "Ready")).To(be(metav1.ConditionUnknown, factsReasonObserving, "last report"))
		connected(metav1.ConditionTrue, switchletReasonRenewing)
		compile()
		Expect(condition(vrf, "Ready").Status).To(Equal(metav1.ConditionTrue))

		By("but keeping what was reported before, so that a restart does not make Ready flap")
		connected(metav1.ConditionUnknown, switchletReasonObserving)
		compile()
		Expect(condition(vrf, "Ready").Status).To(Equal(metav1.ConditionTrue))
	})

	It("keep the objects ready that a held change does not touch", func() {
		changed := &api.SwitchPortChannel{ObjectMeta: metav1.ObjectMeta{Name: name + "-pc1"}, Spec: api.SwitchPortChannelSpec{
			NetworkResourceSpec: vrf.Spec.NetworkResourceSpec, Name: "PortChannel1", Members: []string{"Ethernet0"}}}
		Expect(k8sClient.Create(ctx, changed)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, changed) })
		compile()
		report(applied)
		compile()

		By("pausing the switch, changing one object and adding another")
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sw), sw)).To(Succeed())
		sw.Spec.Paused = true
		Expect(k8sClient.Update(ctx, sw)).To(Succeed())
		Expect(condition(changed, "Ready").Status).To(Equal(metav1.ConditionTrue))
		changed.Spec.Members = []string{"Ethernet0", "Ethernet4"}
		Expect(k8sClient.Update(ctx, changed)).To(Succeed())
		added := newVRF("-vrfc", "VrfC", api.NetworkManagementPolicyManage)
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, added) })
		compile()
		Expect(condition(vrf, "Ready")).To(be(metav1.ConditionTrue, appliedReasonApplied, ""))
		for _, held := range []client.Object{changed, added} {
			Expect(condition(held, "Ready")).To(be(metav1.ConditionFalse, reasonSwitchPaused, "is not delivered: "))
			Expect(condition(held, "Synced").Status).To(Equal(metav1.ConditionFalse))
		}

		By("holding a change above the size budget the same way")
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sw), sw)).To(Succeed())
		sw.Spec.Paused = false
		Expect(k8sClient.Update(ctx, sw)).To(Succeed())
		compiler.SizeBudget = 64
		compile()
		Expect(condition(vrf, "Ready").Status).To(Equal(metav1.ConditionTrue))
		Expect(condition(changed, "Ready")).To(be(metav1.ConditionFalse, compiledReasonTooLarge, "budget"))

		By("holding a change that waits for its rollout stage")
		compiler.SizeBudget, compiler.StagedRollout = 0, true
		fabric := &api.Fabric{ObjectMeta: metav1.ObjectMeta{Name: name}}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sw), sw)).To(Succeed())
		result := compileSwitchConfig(1, []compileSource{{Kind: "VRF", Obj: vrf}, {Kind: "PortChannel", Obj: changed}}, nil)
		current := &api.SwitchConfig{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sc), current)).To(Succeed())
		_, err := compiler.holdBack(ctx, sw, []compileSource{{Kind: "VRF", Obj: vrf}, {Kind: "PortChannel", Obj: changed}}, result, fabric.Name, "rev", "inputs", current)
		Expect(err).NotTo(HaveOccurred())
		Expect(condition(vrf, "Ready").Status).To(Equal(metav1.ConditionTrue))
		Expect(condition(changed, "Ready")).To(be(metav1.ConditionFalse, compiledReasonRolloutPending, fabric.Name))
	})

	It("are not disturbed by the FRR mode of the base configuration, a source without an outcome", func() {
		bgp := &api.SwitchBGP{ObjectMeta: metav1.ObjectMeta{Name: name + "-bgp"}, Spec: api.SwitchBGPSpec{
			NetworkResourceSpec: vrf.Spec.NetworkResourceSpec, VRF: "default", LocalASN: 65101, RouterID: "192.0.2.1"}}
		Expect(k8sClient.Create(ctx, bgp)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, bgp) })
		update := func(change func()) {
			GinkgoHelper()
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sw), sw)).To(Succeed())
			change()
			Expect(k8sClient.Update(ctx, sw)).To(Succeed())
		}
		compile()
		report(applied)
		compile()
		Expect(condition(bgp, "Ready").Status).To(Equal(metav1.ConditionTrue))

		By("keeping the objects ready while the mode is held back")
		update(func() {
			sw.Spec.Paused, sw.Spec.BaseConfiguration = true, &api.BaseConfiguration{FRRMode: api.FRRModeUnified}
		})
		compile()
		Expect(sc.Spec.System).To(BeNil())
		Expect(condition(bgp, "Ready").Status).To(Equal(metav1.ConditionTrue))
		Expect(condition(vrf, "Ready").Status).To(Equal(metav1.ConditionTrue))

		By("following the generation that names the mode")
		update(func() { sw.Spec.Paused = false })
		compile()
		Expect(sc.Spec.System).To(HaveValue(HaveField("FRRMode", "Unified")))
		Expect(condition(bgp, "Ready")).To(be(metav1.ConditionUnknown, appliedReasonPending, "Waiting for the switch"))
		report(rolledBack("apply failed: BGP/default failed: redis: connection refused"))
		compile()
		Expect(condition(bgp, "Ready")).To(be(metav1.ConditionFalse, appliedReasonRolledBack, "because this object failed: BGP/default failed"))
		Expect(condition(vrf, "Ready")).To(be(metav1.ConditionFalse, appliedReasonRolledBack, "because another object failed (BGP/"+bgp.Name+")"))

		report(func(st *api.SwitchConfigStatus, gen int64) { st.FailedGeneration = 0; applied(st, gen) })
		compile()
		Expect(condition(bgp, "Ready").Status).To(Equal(metav1.ConditionTrue))
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sw), sw)).To(Succeed())
		Expect(meta.FindStatusCondition(sw.Status.Conditions, "Ready")).To(BeNil(), "the Switch gets no status of an object")
		Expect(meta.FindStatusCondition(sw.Status.Conditions, ConditionApplied)).To(BeNil())
	})

	It("cover VLANs, ports, breakouts and host objects", func() {
		vlan := &api.SwitchVLAN{ObjectMeta: metav1.ObjectMeta{Name: name + "-v10"}, Spec: api.SwitchVLANSpec{SwitchRef: api.SwitchVLANReference{Name: name}, VLANID: 10,
			ManagementPolicy: api.VLANManagementPolicyManage, ReconcilePolicy: api.VLANReconcilePolicyAdditive,
			Members: []api.SwitchVLANMember{{InterfaceName: "Ethernet0", TaggingMode: "tagged"}}}}
		mtu := uint32(9100)
		port := &api.SwitchInterface{ObjectMeta: metav1.ObjectMeta{Name: name + "-e0"}, Spec: api.SwitchInterfaceSpec{Handle: "e0", NativeName: "Ethernet0",
			SwitchRef: &corev1.LocalObjectReference{Name: name}, ManagementPolicy: api.NetworkManagementPolicyManage, MTU: &mtu, AdminState: api.AdminStateUp}}
		breakout := &api.SwitchPortBreakout{ObjectMeta: metav1.ObjectMeta{Name: name + "-e12"}, Spec: api.SwitchPortBreakoutSpec{SwitchRef: api.SwitchPortBreakoutReference{Name: name},
			Port: "Ethernet12", Mode: "4x25G", ManagementPolicy: api.BreakoutManagementPolicyManage, ChildAdminState: api.AdminStateUp}}
		system := &api.SwitchSystem{ObjectMeta: metav1.ObjectMeta{Name: name + "-system"}, Spec: api.SwitchSystemSpec{
			NetworkResourceSpec: api.NetworkResourceSpec{SwitchRef: api.NetworkSwitchReference{Name: name}, ManagementPolicy: api.NetworkManagementPolicyManage},
			NTP:                 &api.SystemNTP{AdminState: "enabled", DHCP: "disabled", ServerRole: "disabled", Servers: []string{"192.0.2.123"}}}}
		objects := []client.Object{vlan, port, breakout, system}
		for _, obj := range objects {
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, obj) })
		}
		exists := true
		vlan.Status = api.SwitchVLANStatus{Exists: &exists, AdoptionDigest: strings.Repeat("a", 64), RuntimeVerified: true}
		Expect(k8sClient.Status().Update(ctx, vlan)).To(Succeed())
		breakout.Status = api.SwitchPortBreakoutStatus{Mode: "1x100G", RuntimeVerified: true}
		Expect(k8sClient.Status().Update(ctx, breakout)).To(Succeed())

		request := func(obj client.Object) ctrl.Request {
			return ctrl.Request{NamespacedName: client.ObjectKeyFromObject(obj)}
		}
		perKind := func() {
			GinkgoHelper()
			for _, run := range []func() (ctrl.Result, error){
				func() (ctrl.Result, error) {
					return (&SwitchVLANReconciler{Client: k8sClient, APIReader: k8sClient, NewAgentClient: noDial}).Reconcile(ctx, request(vlan))
				},
				func() (ctrl.Result, error) {
					return (&NetworkReconciler{Client: k8sClient, APIReader: k8sClient, Kind: "Port", AllowNetworkConfig: true, NewAgentClient: noDial}).Reconcile(ctx, request(port))
				},
				func() (ctrl.Result, error) {
					return (&SwitchPortBreakoutReconciler{Client: k8sClient, APIReader: k8sClient, AllowBreakout: true, NewAgentClient: noDial}).Reconcile(ctx, request(breakout))
				},
				func() (ctrl.Result, error) {
					return (&HostReconciler{Client: k8sClient, APIReader: k8sClient, Kind: compileKindSystem, AllowHostConfig: true, NewAgentClient: noDial}).Reconcile(ctx, request(system))
				},
			} {
				result, err := run()
				Expect(err).NotTo(HaveOccurred())
				Expect(result).To(Equal(ctrl.Result{}))
			}
			for _, obj := range objects {
				Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), obj)).To(Succeed())
				Expect(obj.GetFinalizers()).To(BeEmpty(), obj.GetName())
			}
		}
		perKind()
		compile()
		for _, obj := range objects {
			Expect(condition(obj, ConditionCompiled).Status).To(Equal(metav1.ConditionTrue), condition(obj, ConditionCompiled).Message)
			Expect(condition(obj, "Ready")).To(be(metav1.ConditionUnknown, appliedReasonPending, ""), obj.GetName())
		}
		Expect(vlan.Status.Exists).To(BeNil())
		Expect(vlan.Status.AdoptionDigest).To(BeEmpty())
		Expect(vlan.Status.RuntimeVerified).To(BeFalse())
		Expect(breakout.Status.Mode).To(BeEmpty())

		report(func(st *api.SwitchConfigStatus, gen int64) {
			applied(st, gen)
			st.VLANs = &api.SwitchConfigVLANsStatus{Generation: gen, Items: []api.SwitchConfigVLANStatus{{ID: 10,
				Members: []api.SwitchVLANObservedMember{{InterfaceName: "Ethernet0", TaggingMode: "tagged"}}}}}
		})
		perKind()
		compile()
		for _, obj := range objects {
			Expect(condition(obj, "Ready")).To(be(metav1.ConditionTrue, appliedReasonApplied, ""), obj.GetName())
		}
		Expect(vlan.Status.Exists).To(HaveValue(BeTrue()))
		Expect(vlan.Status.Members).To(HaveLen(1))
		Expect(vlan.Status.PersistenceVerified).To(BeTrue())
		Expect(condition(port, "Synced").Status).To(Equal(metav1.ConditionTrue))
		Expect(port.Status.PortConfiguration.ConfigurationVerified).To(BeTrue())
		for _, obj := range []client.Object{port, breakout, system} {
			Expect(condition(obj, "RuntimeReady")).To(be(metav1.ConditionUnknown, objectReasonRuntimeNotReported, ""), obj.GetName())
		}
		Expect(condition(system, "RecoveryReady").Status).To(Equal(metav1.ConditionTrue))

		By("writing nothing more")
		versions := map[string]string{}
		for _, obj := range objects {
			versions[obj.GetName()] = obj.GetResourceVersion()
		}
		perKind()
		compile()
		for _, obj := range objects {
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), obj)).To(Succeed())
			Expect(obj.GetResourceVersion()).To(Equal(versions[obj.GetName()]), obj.GetName())
		}

		By("clearing the port configuration once the port declares none")
		port.Spec.MTU = nil
		Expect(k8sClient.Update(ctx, port)).To(Succeed())
		compile()
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(port), port)).To(Succeed())
		Expect(port.Status.PortConfiguration.Conditions).To(BeEmpty())
	})

	It("leave an object with a finalizer of push delivery to its per-kind reconciler, without an error", func() {
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(vrf), vrf)).To(Succeed())
		vrf.Finalizers = []string{networkRecoveryFinalizer}
		vrf.Annotations = map[string]string{networkTargetAnnotation: "of-push-delivery"}
		Expect(k8sClient.Update(ctx, vrf)).To(Succeed())
		perKind := &NetworkReconciler{Client: k8sClient, APIReader: k8sClient, Kind: "VRF", AllowNetworkConfig: true, NewAgentClient: noDial}
		reconcile := func() {
			GinkgoHelper()
			_, err := perKind.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(vrf)})
			Expect(err).NotTo(HaveOccurred())
			compile()
		}
		reconcile()
		report(applied)
		reconcile()
		Expect(condition(vrf, "Ready")).To(be(metav1.ConditionUnknown, networkReasonSwitchletRecoveryPending, networkRecoveryFinalizer))
		Expect(condition(vrf, ConditionApplied).Status).To(Equal(metav1.ConditionTrue))
		version := vrf.ResourceVersion
		reconcile()
		Expect(condition(vrf, "Ready").Reason).To(Equal(networkReasonSwitchletRecoveryPending))
		Expect(vrf.ResourceVersion).To(Equal(version), "one writer per condition")

		By("reporting it like the others once the finalizer is released; the binding of push delivery does not matter")
		old := vrf.DeepCopy()
		vrf.Finalizers = nil
		Expect(k8sClient.Update(ctx, vrf)).To(Succeed())
		Expect(pushFinalizerChanged.Update(event.UpdateEvent{ObjectOld: old, ObjectNew: vrf})).To(BeTrue(), "the compiler takes over")
		reconcile()
		Expect(condition(vrf, "Ready")).To(be(metav1.ConditionTrue, appliedReasonApplied, ""))
		Expect(vrf.Annotations).To(HaveKey(networkTargetAnnotation))
	})

	It("report the VLAN authority of push delivery without an error, whatever the spec says", func() {
		vlan := &api.SwitchVLAN{ObjectMeta: metav1.ObjectMeta{Name: name + "-auth", Finalizers: []string{vlanAuthorityFinalizer}}, Spec: api.SwitchVLANSpec{SwitchRef: api.SwitchVLANReference{Name: name}, VLANID: 20,
			ManagementPolicy: api.VLANManagementPolicyManage, ReconcilePolicy: api.VLANReconcilePolicyAdditive}}
		Expect(k8sClient.Create(ctx, vlan)).To(Succeed())
		DeferCleanup(func() {
			_ = k8sClient.Get(ctx, client.ObjectKeyFromObject(vlan), vlan)
			vlan.Finalizers = nil
			_ = k8sClient.Update(ctx, vlan)
			_ = k8sClient.Delete(ctx, vlan)
		})
		_, err := (&SwitchVLANReconciler{Client: k8sClient, APIReader: k8sClient, NewAgentClient: noDial}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(vlan)})
		Expect(err).NotTo(HaveOccurred())
		compile()
		Expect(condition(vlan, "Ready")).To(be(metav1.ConditionFalse, vlanReasonSwitchletAuthorityPending, "kubectl sonic reprovision finalizers"))
	})

	It("converge under a running manager, and go back to the per-kind reconcilers with push delivery", func() {
		vlan := &api.SwitchVLAN{ObjectMeta: metav1.ObjectMeta{Name: name + "-v30"}, Spec: api.SwitchVLANSpec{SwitchRef: api.SwitchVLANReference{Name: name}, VLANID: 30,
			ManagementPolicy: api.VLANManagementPolicyManage, ReconcilePolicy: api.VLANReconcilePolicyAdditive}}
		Expect(k8sClient.Create(ctx, vlan)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, vlan) })
		mgr, err := ctrl.NewManager(cfg, ctrl.Options{Scheme: k8sClient.Scheme(), Metrics: metricsserver.Options{BindAddress: "0"}, Controller: ctrlconfig.Controller{SkipNameValidation: ptrTo(true)}})
		Expect(err).NotTo(HaveOccurred())
		// Other specs leave push switches behind: only dials of this switch
		// count.
		var ours atomic.Int64
		dial := func(_ context.Context, _ client.Reader, ref *corev1.LocalObjectReference, _ string) (agentclient.SwitchAgentClient, error) {
			if ref.Name == name {
				ours.Add(1)
			}
			return nil, errors.New("no agent")
		}
		Expect((&SwitchConfigReconciler{Client: mgr.GetClient()}).SetupWithManager(mgr)).To(Succeed())
		Expect((&NetworkReconciler{Client: mgr.GetClient(), Kind: "VRF", AllowNetworkConfig: true, NewAgentClient: dial}).SetupWithManager(mgr)).To(Succeed())
		Expect((&SwitchVLANReconciler{Client: mgr.GetClient(), APIReader: mgr.GetAPIReader(), NewAgentClient: dial}).SetupWithManager(mgr)).To(Succeed())
		runCtx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() { defer close(done); _ = mgr.Start(runCtx) }()
		DeferCleanup(func() { cancel(); <-done })
		ready := func(obj client.Object) func() string {
			return func() string {
				if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
					return err.Error()
				}
				c := meta.FindStatusCondition(*readyConditions(obj), "Ready")
				if c == nil {
					return ""
				}
				return string(c.Status) + "/" + c.Reason
			}
		}
		const wait, tick = 20 * time.Second, 100 * time.Millisecond
		Eventually(ready(vrf), wait, tick).Should(Equal("Unknown/" + appliedReasonPending))
		Eventually(ready(vlan), wait, tick).Should(Equal("Unknown/" + appliedReasonPending))
		sc.Name, sc.Namespace = name, api.SwitchConfigNamespace
		Eventually(func() int {
			_ = k8sClient.Get(ctx, client.ObjectKeyFromObject(sc), sc)
			return len(sc.Spec.VRFs) + len(sc.Spec.VLANs)
		}, wait, tick).Should(Equal(3))
		report(applied)
		Eventually(ready(vrf), wait, tick).Should(Equal("True/" + appliedReasonApplied))
		Eventually(ready(vlan), wait, tick).Should(Equal("True/" + appliedReasonApplied))
		versions := vrf.ResourceVersion + vlan.ResourceVersion
		Consistently(func() string { _, _ = ready(vrf)(), ready(vlan)(); return vrf.ResourceVersion + vlan.ResourceVersion }, 3*time.Second, tick).Should(Equal(versions))
		Expect(ours.Load()).To(BeZero())

		By("noticing that the switchlet stopped")
		Eventually(func() error {
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(sw), sw); err != nil {
				return err
			}
			meta.SetStatusCondition(&sw.Status.Conditions, metav1.Condition{Type: api.SwitchConditionSwitchletConnected, Status: metav1.ConditionFalse, Reason: switchletReasonLeaseExpired})
			return k8sClient.Status().Update(ctx, sw)
		}, wait, tick).Should(Succeed())
		Eventually(ready(vrf), wait, tick).Should(Equal("Unknown/" + factsReasonNotConnected))

		By("handing the objects back when the switch is delivered by push")
		Eventually(func() error {
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(sw), sw); err != nil {
				return err
			}
			sw.Spec.ConfigDelivery = api.ConfigDeliveryPush
			return k8sClient.Update(ctx, sw)
		}, wait, tick).Should(Succeed())
		Expect(switchutil.DeliveredBySwitchlet(sw)).To(BeFalse())
		Eventually(ours.Load, wait, tick).Should(BeNumerically(">=", 2))
		Eventually(ready(vlan), wait, tick).ShouldNot(ContainSubstring(factsReasonNotConnected))
	})
})
