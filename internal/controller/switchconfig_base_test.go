// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	switchUtil "github.com/kubermatic-labs/sonic-operator/internal/switch_util"
)

func baseSwitch(delivery api.ConfigDelivery, mode api.FRRMode) *api.Switch {
	return &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: "leaf1", UID: "switch-uid", Generation: 1},
		Spec: api.SwitchSpec{ConfigDelivery: delivery, BaseConfiguration: &api.BaseConfiguration{FRRMode: mode}}}
}

func TestSwitchConfigCompileBaseFRRMode(t *testing.T) {
	enableSwitchletDelivery(t, true)
	const unified = api.FRRModeUnified
	bgp := func(f *compileFixture, policy api.NetworkManagementPolicy, mode string) {
		spec := api.SwitchBGPSpec{NetworkResourceSpec: f.common(policy), Mode: mode, VRF: "default", LocalASN: 65101, RouterID: "192.0.2.1"}
		if mode == "Traditional" {
			spec.Prefixes = []api.NetworkPrefix{"192.0.2.1/32"}
		}
		f.add("BGP", &api.SwitchBGP{ObjectMeta: om("bgp"), Spec: spec})
	}
	migration := func(f *compileFixture, policy api.NetworkManagementPolicy, mode string) *api.SwitchFRRMigration {
		return &api.SwitchFRRMigration{ObjectMeta: om("frr"), Spec: api.SwitchFRRMigrationSpec{NetworkResourceSpec: f.common(policy), Mode: mode}}
	}
	manage, observe := api.NetworkManagementPolicyManage, api.NetworkManagementPolicyObserve
	for _, tc := range []struct {
		name    string
		sw      *api.Switch
		objects func(f *compileFixture)
		want    string
		claimed bool
	}{
		{name: "BGP", sw: baseSwitch(api.ConfigDeliverySwitchlet, unified), objects: func(f *compileFixture) { bgp(f, manage, "") }, want: "Unified"},
		{name: "push delivery", sw: baseSwitch(api.ConfigDeliveryPush, unified), objects: func(f *compileFixture) { bgp(f, manage, "") }},
		{name: "no mode in the base configuration", sw: baseSwitch(api.ConfigDeliverySwitchlet, ""), objects: func(f *compileFixture) { bgp(f, manage, "") }},
		{name: "no BGP", sw: baseSwitch(api.ConfigDeliverySwitchlet, unified), objects: func(f *compileFixture) {
			f.add("VRF", &api.SwitchVRF{ObjectMeta: om("blue"), Spec: api.SwitchVRFSpec{NetworkResourceSpec: f.common(manage), Name: "VrfBlue"}})
		}},
		{name: "observed BGP", sw: baseSwitch(api.ConfigDeliverySwitchlet, unified), objects: func(f *compileFixture) { bgp(f, observe, "") }},
		// The base configuration never takes an object out of the generation:
		// that would remove its BGP from the switch.
		{name: "Traditional BGP stays compiled", sw: baseSwitch(api.ConfigDeliverySwitchlet, unified), objects: func(f *compileFixture) { bgp(f, manage, "Traditional") }, want: "Unified"},
		{name: "an approved migration decides", sw: baseSwitch(api.ConfigDeliverySwitchlet, unified), objects: func(f *compileFixture) {
			f.add("FRRMigration", approvedFRRMigration(migration(f, manage, "Traditional")))
			bgp(f, manage, "Traditional")
		}, want: "Traditional", claimed: true},
		{name: "a migration without approval leaves the mode open", sw: baseSwitch(api.ConfigDeliverySwitchlet, unified), objects: func(f *compileFixture) {
			f.add("FRRMigration", migration(f, manage, "Traditional"))
			bgp(f, manage, "")
		}},
		{name: "an observed migration decides nothing", sw: baseSwitch(api.ConfigDeliverySwitchlet, unified), objects: func(f *compileFixture) {
			f.add("FRRMigration", migration(f, observe, "Traditional"))
			bgp(f, manage, "")
		}, want: "Unified"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &compileFixture{switchName: "leaf1"}
			tc.objects(f)
			without := compileSwitchConfig(1, f.sources, nil)
			r := compileSwitchConfig(1, append(f.sources, baseConfigurationSource(tc.sw)...), nil)
			got := ""
			if r.Spec.System != nil {
				got = r.Spec.System.FRRMode
			}
			if got != tc.want || frrModeClaimed(r.Spec) != tc.claimed {
				t.Errorf("mode %q, claimed %v; want %q, %v", got, frrModeClaimed(r.Spec), tc.want, tc.claimed)
			}
			// Nothing else of the SwitchConfig changes, and no object.
			r.Spec.System, without.Spec.System = nil, nil
			if !specEqual(&r.Spec, &without.Spec) {
				t.Errorf("the base configuration changes more than the mode")
			}
			if len(r.Outcomes) != len(without.Outcomes) {
				t.Fatalf("outcomes %v, want %v", r.Outcomes, without.Outcomes)
			}
			for id, o := range without.Outcomes {
				if r.Outcomes[id].Compiled != o.Compiled || r.Outcomes[id].Reason != o.Reason {
					t.Errorf("%s: %+v, want %+v", id, r.Outcomes[id], o)
				}
			}
		})
	}
}

func TestCompileInputsCoverTheBaseFRRMode(t *testing.T) {
	enableSwitchletDelivery(t, true)
	inputs := func(sw *api.Switch) string { return compileInputs(1, baseConfigurationSource(sw)) }
	none, unified := compileInputs(1, nil), inputs(baseSwitch(api.ConfigDeliverySwitchlet, api.FRRModeUnified))
	if unified == none {
		t.Error("the mode does not change the digest")
	}
	if inputs(baseSwitch(api.ConfigDeliverySwitchlet, "")) != none || inputs(baseSwitch(api.ConfigDeliveryPush, api.FRRModeUnified)) != none {
		t.Error("a mode the compiler does not read changes the digest")
	}
	// Other changes of the Switch do not make the rollout wait for the compiler.
	other := baseSwitch(api.ConfigDeliverySwitchlet, api.FRRModeUnified)
	other.Generation, other.Spec.Paused = 7, true
	if inputs(other) != unified {
		t.Error("another change of the Switch changes the digest")
	}
}

var _ = Describe("FRR mode of the base configuration", func() {
	BeforeEach(func() {
		ensureSwitchConfigNamespace()
		before := switchUtil.SwitchletDeliveryEnabled()
		switchUtil.EnableSwitchletDelivery(true)
		DeferCleanup(func() { switchUtil.EnableSwitchletDelivery(before) })
	})

	It("reaches the SwitchConfig, stable and through a staged rollout", func() {
		const name, fabric = "base-frr-leaf", "base-frr"
		Expect(k8sClient.Create(ctx, &api.Fabric{ObjectMeta: metav1.ObjectMeta{Name: fabric}, Spec: api.FabricSpec{Rollout: &api.FabricRollout{}}})).To(Succeed())
		sw := &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{api.FabricLabel: fabric}}, Spec: api.SwitchSpec{ConfigDelivery: api.ConfigDeliverySwitchlet}}
		Expect(k8sClient.Create(ctx, sw)).To(Succeed())
		Expect(k8sClient.Create(ctx, &api.SwitchBGP{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: api.SwitchBGPSpec{
			NetworkResourceSpec: api.NetworkResourceSpec{SwitchRef: api.NetworkSwitchReference{Name: name}, ManagementPolicy: api.NetworkManagementPolicyManage},
			VRF:                 "default", LocalASN: 65101, RouterID: "192.0.2.1"}})).To(Succeed())
		compile := func() *api.SwitchConfig {
			GinkgoHelper()
			r := &SwitchConfigReconciler{Client: k8sClient, APIReader: k8sClient, StagedRollout: true}
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: name}})
			Expect(err).NotTo(HaveOccurred())
			sc := &api.SwitchConfig{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: name}, sc)).To(Succeed())
			return sc
		}
		now := time.Now().Add(time.Hour)
		step := func() *api.FabricRolloutStatus {
			GinkgoHelper()
			r := &FabricRolloutReconciler{Client: k8sClient, Now: func() time.Time { return now }}
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: fabric}})
			Expect(err).NotTo(HaveOccurred())
			f := &api.Fabric{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Name: fabric}, f)).To(Succeed())
			return f.Status.Rollout
		}
		first := compile()
		Expect(first.Spec.System).To(BeNil())

		By("holding the new generation back until the rollout releases it")
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sw), sw)).To(Succeed())
		sw.Spec.BaseConfiguration = &api.BaseConfiguration{FRRMode: api.FRRModeUnified}
		Expect(k8sClient.Update(ctx, sw)).To(Succeed())
		Expect(compile().Generation).To(Equal(first.Generation))
		st := step()
		Expect(releaseNames(st.Batch)).To(Equal([]string{name}), "%s: %s", st.Reason, st.Message)
		second := compile()
		Expect(second.Generation).To(Equal(first.Generation + 1))
		Expect(second.Spec.System).To(HaveValue(HaveField("FRRMode", "Unified")))
		Expect(compile().Generation).To(Equal(second.Generation), "the same input gives no new generation")
	})
})
