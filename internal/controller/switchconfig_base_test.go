// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"slices"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

func baseSwitch(mode api.FRRMode) *api.Switch {
	return &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: "leaf1", UID: "switch-uid", Generation: 1},
		Spec: api.SwitchSpec{BaseConfiguration: &api.BaseConfiguration{FRRMode: mode}}}
}

func TestSwitchConfigCompileBaseFRRMode(t *testing.T) {
	const unified = api.FRRModeUnified
	bgp := func(f *compileFixture, policy api.NetworkManagementPolicy, mode string) {
		spec := api.SwitchBGPSpec{NetworkResourceSpec: f.common(policy), Mode: mode, VRF: "default", LocalASN: 65101, RouterID: "192.0.2.1"}
		if mode == "Traditional" {
			spec.Prefixes = []api.NetworkPrefix{"192.0.2.1/32"}
		}
		f.add("BGP", &api.SwitchBGP{ObjectMeta: om("bgp"), Spec: spec})
	}
	manage, observe := api.NetworkManagementPolicyManage, api.NetworkManagementPolicyObserve
	for _, tc := range []struct {
		name    string
		sw      *api.Switch
		objects func(f *compileFixture)
		want    string
	}{
		{name: "BGP", sw: baseSwitch(unified), objects: func(f *compileFixture) { bgp(f, manage, "") }, want: "Unified"},
		{name: "no mode in the base configuration", sw: baseSwitch(""), objects: func(f *compileFixture) { bgp(f, manage, "") }},
		{name: "no BGP", sw: baseSwitch(unified), objects: func(f *compileFixture) {
			f.add("VRF", &api.SwitchVRF{ObjectMeta: om("blue"), Spec: api.SwitchVRFSpec{NetworkResourceSpec: f.common(manage), Name: "VrfBlue"}})
		}},
		{name: "observed BGP", sw: baseSwitch(unified), objects: func(f *compileFixture) { bgp(f, observe, "") }},
		// The base configuration never takes an object out of the generation:
		// that would remove its BGP from the switch.
		{name: "Traditional BGP stays compiled", sw: baseSwitch(unified), objects: func(f *compileFixture) { bgp(f, manage, "Traditional") }, want: "Unified"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &compileFixture{switchName: "leaf1"}
			tc.objects(f)
			without := compileSwitchConfig(1, f.sources, nil)
			r := compileSwitchConfig(1, append(f.sources, baseConfigurationSource(tc.sw, nil)...), nil)
			got := ""
			if r.Spec.System != nil {
				got = r.Spec.System.FRRMode
			}
			if got != tc.want || frrModeClaimed(r.Spec) {
				t.Errorf("mode %q, claimed %v; want %q, not claimed", got, frrModeClaimed(r.Spec), tc.want)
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
	inputs := func(sw *api.Switch) string { return compileInputs(1, baseConfigurationSource(sw, nil)) }
	none, unified := compileInputs(1, nil), inputs(baseSwitch(api.FRRModeUnified))
	if unified == none {
		t.Error("the mode does not change the digest")
	}
	if inputs(baseSwitch("")) != none {
		t.Error("a mode the compiler does not read changes the digest")
	}
	// Other changes of the Switch do not make the rollout wait for the compiler.
	other := baseSwitch(api.FRRModeUnified)
	other.Generation, other.Spec.Paused = 7, true
	if inputs(other) != unified {
		t.Error("another change of the Switch changes the digest")
	}
}

// capableConfig is the SwitchConfig of a switch whose switchlet reports
// capabilities.
func capableConfig(capabilities ...string) *api.SwitchConfig {
	return &api.SwitchConfig{Status: api.SwitchConfigStatus{Driver: &api.SwitchConfigDriverStatus{Capabilities: capabilities}}}
}

func TestSwitchConfigCompileBaseBreakouts(t *testing.T) {
	sw := baseSwitch("")
	sw.Spec.BaseConfiguration.Breakouts = []api.BaseBreakout{{Port: "Ethernet8", Mode: "2x50G"}, {Port: "Ethernet0", Mode: "4x25G[10G]"}}
	capable := capableConfig(api.SwitchConfigCapabilityBreakout)
	compile := func(sw *api.Switch, current *api.SwitchConfig) *api.SwitchConfigSpec {
		r := compileSwitchConfig(1, baseConfigurationSource(sw, current), nil)
		if len(r.Outcomes) != 0 {
			t.Errorf("the base configuration has outcomes: %v", r.Outcomes)
		}
		return &r.Spec
	}
	want := []api.SwitchConfigBreakout{{Port: "Ethernet0", Mode: "4x25G[10G]", ChildAdminState: api.AdminStateDown}, {Port: "Ethernet8", Mode: "2x50G", ChildAdminState: api.AdminStateDown}}
	if got := compile(sw, capable); !slices.Equal(got.Breakouts, want) || got.System != nil {
		t.Errorf("%+v", got)
	}
	// The order of the list does not matter.
	inputs := func(sw *api.Switch, current *api.SwitchConfig) string {
		return compileInputs(1, baseConfigurationSource(sw, current))
	}
	other := sw.DeepCopy()
	slices.Reverse(other.Spec.BaseConfiguration.Breakouts)
	if !specEqual(compile(sw, capable), compile(other, capable)) || inputs(sw, capable) != inputs(other, capable) {
		t.Error("the order of the list changes the SwitchConfig")
	}
	other.Spec.BaseConfiguration.Breakouts[0].Mode = "1x100G"
	if specEqual(compile(sw, capable), compile(other, capable)) || inputs(sw, capable) == inputs(other, capable) {
		t.Error("another mode does not change the SwitchConfig and the digest")
	}
	// Without the capability the breakouts are for the first boot only, and
	// neither the SwitchConfig nor the digest change with a manager update.
	for _, current := range []*api.SwitchConfig{nil, {}, capableConfig(api.SwitchConfigCapabilityPause)} {
		if got := compile(sw, current); got.Breakouts != nil || !specEqual(got, compile(baseSwitch(""), nil)) || inputs(sw, current) != compileInputs(1, nil) {
			t.Errorf("breakouts for a switchlet that does not apply them: %+v", got)
		}
	}
	unified := sw.DeepCopy()
	unified.Spec.BaseConfiguration.FRRMode = api.FRRModeUnified
	if inputs(unified, nil) != inputs(baseSwitch(api.FRRModeUnified), nil) || inputs(unified, capable) == inputs(unified, nil) {
		t.Error("the digest with an FRR mode")
	}
}

var _ = Describe("Port breakouts of the base configuration", func() {
	BeforeEach(func() {
		ensureSwitchConfigNamespace()
	})

	It("reach the SwitchConfig once the switchlet reports the capability", func() {
		const name = "base-breakout-leaf"
		sw := &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: api.SwitchSpec{
			BaseConfiguration: &api.BaseConfiguration{Breakouts: []api.BaseBreakout{{Port: "Ethernet0", Mode: "4x25G"}}}}}
		Expect(k8sClient.Create(ctx, sw)).To(Succeed())
		compile := func() *api.SwitchConfig {
			GinkgoHelper()
			r := &SwitchConfigReconciler{Client: k8sClient, APIReader: k8sClient}
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: name}})
			Expect(err).NotTo(HaveOccurred())
			sc := &api.SwitchConfig{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: name}, sc)).To(Succeed())
			return sc
		}
		breakouts := func(modes []api.BaseBreakout) {
			GinkgoHelper()
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sw), sw)).To(Succeed())
			sw.Spec.BaseConfiguration.Breakouts = modes
			Expect(k8sClient.Update(ctx, sw)).To(Succeed())
		}
		first := compile()
		Expect(first.Spec.Breakouts).To(BeEmpty())
		breakouts([]api.BaseBreakout{{Port: "Ethernet0", Mode: "2x50G"}})
		Expect(compile().Generation).To(Equal(first.Generation), "nothing for a switchlet without the capability")

		first.Status.Driver = &api.SwitchConfigDriverStatus{Name: "test", Capabilities: []string{api.SwitchConfigCapabilityBreakout}}
		Expect(k8sClient.Status().Update(ctx, first)).To(Succeed())
		second := compile()
		Expect(second.Generation).To(Equal(first.Generation + 1))
		Expect(second.Spec.Breakouts).To(Equal([]api.SwitchConfigBreakout{{Port: "Ethernet0", Mode: "2x50G", ChildAdminState: api.AdminStateDown}}))
		Expect(compile().Generation).To(Equal(second.Generation), "the same input gives no new generation")

		breakouts([]api.BaseBreakout{{Port: "Ethernet0", Mode: "4x25G"}})
		third := compile()
		Expect(third.Generation).To(Equal(second.Generation + 1))
		Expect(third.Spec.Breakouts).To(HaveLen(1))
	})
})

var _ = Describe("FRR mode of the base configuration", func() {
	BeforeEach(func() {
		ensureSwitchConfigNamespace()
	})

	It("reaches the SwitchConfig, stable and through a staged rollout", func() {
		const name, fabric = "base-frr-leaf", "base-frr"
		Expect(k8sClient.Create(ctx, &api.Fabric{ObjectMeta: metav1.ObjectMeta{Name: fabric}, Spec: api.FabricSpec{Rollout: &api.FabricRollout{}}})).To(Succeed())
		sw := &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{api.FabricLabel: fabric}}}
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
