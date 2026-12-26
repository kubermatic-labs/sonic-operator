// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlconfig "sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	switchUtil "github.com/kubermatic-labs/sonic-operator/internal/switch_util"
)

// mlagSpecPair returns matching SwitchMLAGs of the switches a and b.
func mlagSpecPair(a, b string) (*api.SwitchMLAG, *api.SwitchMLAG) {
	side := func(sw, peer string, local, remote api.RedundancyIPv4) *api.SwitchMLAG {
		return &api.SwitchMLAG{ObjectMeta: metav1.ObjectMeta{Name: sw + "-mlag"}, Spec: api.SwitchMLAGSpec{
			NetworkResourceSpec: api.NetworkResourceSpec{SwitchRef: api.NetworkSwitchReference{Name: sw}, ManagementPolicy: api.NetworkManagementPolicyManage},
			PeerSwitchRef:       api.NetworkSwitchReference{Name: peer}, DomainID: 1, LocalAddress: local, PeerAddress: remote, PeerLink: "PortChannel100",
			Members: []api.MLAGPortChannel{"PortChannel20", "PortChannel10"},
		}}
	}
	return side(a, b, "192.0.2.1", "192.0.2.2"), side(b, a, "192.0.2.2", "192.0.2.1")
}

var _ = Describe("MLAG release to switchlets", func() {
	var (
		n            int
		a, b         string
		mlagA, mlagB *api.SwitchMLAG
		r            *SwitchConfigReconciler
		before       bool
	)
	BeforeEach(func() {
		ensureSwitchConfigNamespace()
		before = switchUtil.SwitchletDeliveryEnabled()
		switchUtil.EnableSwitchletDelivery(true)
		n++
		a, b = fmt.Sprintf("mlag-%d-a", n), fmt.Sprintf("mlag-%d-b", n)
		r = &SwitchConfigReconciler{Client: k8sClient, APIReader: k8sClient}
		for i, name := range []string{a, b} {
			sw := &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: api.SwitchSpec{ConfigDelivery: api.ConfigDeliverySwitchlet,
				Management: api.Management{Host: fmt.Sprintf("203.0.113.%d", i+1), Port: "50051"}}}
			Expect(k8sClient.Create(ctx, sw)).To(Succeed())
		}
		mlagA, mlagB = mlagSpecPair(a, b)
	})
	AfterEach(func() {
		switchUtil.EnableSwitchletDelivery(before)
		for _, obj := range []client.Object{mlagA, mlagB, &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: a}}, &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: b}},
			&api.SwitchVRF{ObjectMeta: metav1.ObjectMeta{Name: a + "-vrf"}},
			&api.SwitchConfig{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: a}}, &api.SwitchConfig{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: b}}} {
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, obj))).To(Succeed())
		}
	})

	compile := func() {
		GinkgoHelper()
		for range 2 {
			for _, name := range []string{b, a} {
				_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: name}})
				Expect(err).NotTo(HaveOccurred())
			}
		}
	}
	config := func(name string) *api.SwitchConfig {
		GinkgoHelper()
		sc := &api.SwitchConfig{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: name}, sc)).To(Succeed())
		return sc
	}
	status := func(name string, edit func(*api.SwitchConfig)) {
		GinkgoHelper()
		sc := config(name)
		edit(sc)
		Expect(k8sClient.Status().Update(ctx, sc)).To(Succeed())
	}
	mode := func(name string) api.SwitchConfigMLAGMode {
		GinkgoHelper()
		if m := config(name).Spec.MLAG; m != nil {
			return m.Mode
		}
		return "none"
	}
	connect := func(name string, s metav1.ConditionStatus) {
		GinkgoHelper()
		sw := &api.Switch{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, sw)).To(Succeed())
		meta.SetStatusCondition(&sw.Status.Conditions, metav1.Condition{Type: api.SwitchConditionSwitchletConnected, Status: s, Reason: "Test"})
		Expect(k8sClient.Status().Update(ctx, sw)).To(Succeed())
	}
	// apply is the switchlet applying the current generation.
	apply := func(names ...string) {
		GinkgoHelper()
		for _, name := range names {
			status(name, func(sc *api.SwitchConfig) {
				sc.Status.AppliedGeneration = sc.Generation
				sc.Status.Driver = &api.SwitchConfigDriverStatus{Name: "sonic-community", Capabilities: []string{"bgp", api.SwitchConfigCapabilityMLAG}}
			})
		}
	}
	report := func(name string, edits ...func(*api.SwitchConfigMLAGStatus)) {
		GinkgoHelper()
		status(name, func(sc *api.SwitchConfig) {
			Expect(sc.Spec.MLAG).NotTo(BeNil())
			sc.Status.MLAG = &api.SwitchConfigMLAGStatus{CheckID: sc.Spec.MLAG.CheckID, Eligible: true, Reason: api.SwitchConfigMLAGReasonEligible, CheckedAt: metav1.Now()}
			for _, edit := range edits {
				edit(sc.Status.MLAG)
			}
		})
	}
	aged := func(d time.Duration) func(*api.SwitchConfigMLAGStatus) {
		return func(s *api.SwitchConfigMLAGStatus) { s.CheckedAt = metav1.NewTime(time.Now().Add(-d)) }
	}
	compiled := func(m *api.SwitchMLAG) *metav1.Condition {
		GinkgoHelper()
		got := &api.SwitchMLAG{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(m), got)).To(Succeed())
		c := meta.FindStatusCondition(got.Status.Conditions, ConditionCompiled)
		Expect(c).NotTo(BeNil())
		return c
	}
	edit := func(m *api.SwitchMLAG, f func(*api.SwitchMLAGSpec)) {
		GinkgoHelper()
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(m), m)).To(Succeed())
		f(&m.Spec)
		Expect(k8sClient.Update(ctx, m)).To(Succeed())
	}
	// checking brings the pair to CheckOnly on both sides, applied and
	// connected, without reports.
	checking := func() {
		GinkgoHelper()
		Expect(k8sClient.Create(ctx, mlagA)).To(Succeed())
		Expect(k8sClient.Create(ctx, mlagB)).To(Succeed())
		compile()
		apply(a, b)
		connect(a, metav1.ConditionTrue)
		connect(b, metav1.ConditionTrue)
		compile()
		apply(a, b)
		Expect(mode(a)).To(Equal(api.SwitchConfigMLAGCheckOnly))
		Expect(mode(b)).To(Equal(api.SwitchConfigMLAGCheckOnly))
	}
	release := func() {
		GinkgoHelper()
		report(a)
		report(b)
		compile()
		apply(a)
		report(b)
		compile()
		apply(b)
		compile()
		Expect(mode(a)).To(Equal(api.SwitchConfigMLAGApply))
		Expect(mode(b)).To(Equal(api.SwitchConfigMLAGApply))
	}

	It("checks both sides and releases one switch after the other", func() {
		Expect(k8sClient.Create(ctx, mlagA)).To(Succeed())
		Expect(k8sClient.Create(ctx, mlagB)).To(Succeed())

		By("writing no section for a switchlet that does not say it knows it")
		compile()
		Expect(mode(a)).To(BeEquivalentTo("none"))
		Expect(compiled(mlagA)).To(And(HaveField("Reason", compiledReasonMLAGPending), HaveField("Message", ContainSubstring("capability mlag"))))
		apply(a)
		compile()
		Expect(mode(a)).To(BeEquivalentTo("none"), "the peer does not report the capability")
		apply(b)

		By("asking both to check")
		compile()
		sa, sb := config(a).Spec.MLAG, config(b).Spec.MLAG
		Expect(sa.Mode).To(Equal(api.SwitchConfigMLAGCheckOnly))
		Expect(sb.Mode).To(Equal(api.SwitchConfigMLAGCheckOnly))
		Expect(sa.CheckID).NotTo(BeEmpty())
		Expect(sa.CheckID).To(Equal(sb.CheckID))
		Expect(sa.PeerSwitch).To(Equal(b))
		Expect(sb.PeerSwitch).To(Equal(a))
		Expect(sa.Members).To(Equal([]api.MLAGPortChannel{"PortChannel10", "PortChannel20"}))
		Expect(compiled(mlagA)).To(HaveField("Status", metav1.ConditionFalse))
		apply(a, b)
		connect(a, metav1.ConditionTrue)
		connect(b, metav1.ConditionTrue)
		checkOnly := config(a).Generation

		By("waiting for both reports")
		report(a)
		compile()
		Expect(mode(a)).To(Equal(api.SwitchConfigMLAGCheckOnly))
		Expect(compiled(mlagA).Message).To(ContainSubstring(b + " has not reported"))
		report(b)

		By("releasing the first switch only, as a new generation with the same checkID")
		compile()
		compile()
		Expect(mode(a)).To(Equal(api.SwitchConfigMLAGApply))
		Expect(config(a).Spec.MLAG.CheckID).To(Equal(sa.CheckID))
		Expect(config(a).Generation).To(Equal(checkOnly + 1))
		Expect(mode(b)).To(Equal(api.SwitchConfigMLAGCheckOnly))
		Expect(compiled(mlagB)).To(And(HaveField("Reason", compiledReasonMLAGWaiting), HaveField("Message", ContainSubstring(a+" goes first"))))
		Expect(compiled(mlagA)).To(HaveField("Status", metav1.ConditionTrue))

		By("releasing the second once the first applied and confirmed it; the first one's report no longer matters")
		apply(a)
		report(a, aged(time.Hour))
		compile()
		Expect(mode(b)).To(Equal(api.SwitchConfigMLAGApply))
		Expect(config(b).Spec.MLAG.CheckID).To(Equal(sa.CheckID))
		apply(b)
		compile()
		Expect(compiled(mlagB)).To(HaveField("Status", metav1.ConditionTrue))

		By("writing nothing more")
		va, vb := config(a).ResourceVersion, config(b).ResourceVersion
		compile()
		Expect(config(a).ResourceVersion).To(Equal(va))
		Expect(config(b).ResourceVersion).To(Equal(vb))
	})

	DescribeTable("gives neither side MLAG when the pair does not match",
		func(change func(), message string) {
			change()
			for _, m := range []*api.SwitchMLAG{mlagA, mlagB} {
				if m.ResourceVersion == "" {
					Expect(k8sClient.Create(ctx, m)).To(Succeed())
				}
			}
			compile()
			apply(a, b)
			compile()
			Expect(mode(a)).To(BeEquivalentTo("none"))
			Expect(mode(b)).To(BeEquivalentTo("none"))
			Expect(compiled(mlagA)).To(And(HaveField("Status", metav1.ConditionFalse), HaveField("Reason", compiledReasonMLAGMismatch), HaveField("Message", ContainSubstring(message))))
			// A second SwitchMLAG on one switch is a conflict there already.
			Expect(compiled(mlagB)).To(And(HaveField("Status", metav1.ConditionFalse), HaveField("Reason", BeElementOf(compiledReasonMLAGMismatch, compiledReasonConflict))))
		},
		Entry("addresses", func() { mlagB.Spec.PeerAddress = "192.0.2.9" }, "localAddress is 192.0.2.1 here and peerAddress 192.0.2.9 there"),
		Entry("domain", func() { mlagB.Spec.DomainID = 2 }, "domainID is 1 here and 2 there"),
		Entry("keepalive", func() { mlagB.Spec.KeepaliveInterval = 2 }, "keepaliveInterval is 1 here and 2 there"),
		Entry("session timeout", func() { mlagB.Spec.SessionTimeout = 60 }, "sessionTimeout is 30 here and 60 there"),
		Entry("the same endpoint", func() {
			sw := &api.Switch{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Name: b}, sw)).To(Succeed())
			sw.Spec.Management.Host = "203.0.113.1"
			Expect(k8sClient.Update(ctx, sw)).To(Succeed())
		}, "the same management endpoint"),
		Entry("two SwitchMLAGs on the peer", func() {
			second, _ := mlagSpecPair(b, a)
			second.Name, second.Spec.DomainID, second.Spec.PeerLink = b+"-second", 7, "PortChannel101"
			Expect(k8sClient.Create(ctx, second)).To(Succeed())
			DeferCleanup(func() { Expect(k8sClient.Delete(ctx, second)).To(Succeed()) })
		}, "has 2 SwitchMLAGs"),
	)

	It("refuses a peer that is not there, does not manage or is delivered by push", func() {
		Expect(k8sClient.Create(ctx, mlagA)).To(Succeed())
		compile()
		apply(a, b)
		compile()
		Expect(mode(a)).To(BeEquivalentTo("none"))
		Expect(compiled(mlagA).Message).To(ContainSubstring("has no SwitchMLAG"))

		mlagB.Spec.ManagementPolicy = api.NetworkManagementPolicyObserve
		Expect(k8sClient.Create(ctx, mlagB)).To(Succeed())
		compile()
		Expect(mode(a)).To(BeEquivalentTo("none"))
		Expect(compiled(mlagA).Message).To(ContainSubstring("managementPolicy Manage"))

		edit(mlagB, func(s *api.SwitchMLAGSpec) { s.ManagementPolicy = api.NetworkManagementPolicyManage })
		sw := &api.Switch{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: b}, sw)).To(Succeed())
		sw.Spec.ConfigDelivery = api.ConfigDeliveryPush
		Expect(k8sClient.Update(ctx, sw)).To(Succeed())
		compile()
		Expect(mode(a)).To(BeEquivalentTo("none"))
		Expect(compiled(mlagA).Message).To(ContainSubstring("delivered by push"))
		Expect(config(b).Spec.MLAG).To(And(HaveField("Mode", BeEmpty()), HaveField("PeerSwitch", BeEmpty()), HaveField("CheckID", BeEmpty())), "push delivery gets the section it always got")
	})

	DescribeTable("does not release on",
		func(change func(), reason, message string) {
			checking()
			report(a)
			report(b)
			change()
			compile()
			Expect(mode(a)).To(Equal(api.SwitchConfigMLAGCheckOnly))
			Expect(mode(b)).To(Equal(api.SwitchConfigMLAGCheckOnly))
			Expect(compiled(mlagA)).To(And(HaveField("Reason", reason), HaveField("Message", ContainSubstring(message))))
		},
		Entry("an old report", func() { report(b, aged(10*time.Minute)) }, compiledReasonMLAGPending, "no recent report"),
		Entry("a report from the future", func() { report(b, aged(-10*time.Minute)) }, compiledReasonMLAGPending, "no recent report"),
		Entry("a report of another checkID", func() { report(b, func(s *api.SwitchConfigMLAGStatus) { s.CheckID = "other" }) }, compiledReasonMLAGPending, "has not reported"),
		Entry("an ineligible peer", func() {
			report(b, func(s *api.SwitchConfigMLAGStatus) {
				s.Eligible, s.Reason, s.Message = false, api.SwitchConfigMLAGReasonConsumer, "no iccpd"
			})
		}, compiledReasonMLAGNotEligible, "ConsumerNotReady: no iccpd"),
		Entry("an ineligible own side", func() {
			report(a, func(s *api.SwitchConfigMLAGStatus) {
				s.Eligible, s.Reason = false, api.SwitchConfigMLAGReasonDependency
			})
		}, compiledReasonMLAGNotEligible, "DependencyMissing"),
		Entry("a disconnected peer", func() { connect(b, metav1.ConditionFalse) }, compiledReasonMLAGPending, "no connected switchlet"),
		Entry("a peer whose connection is not known, as after a manager restart", func() { connect(b, metav1.ConditionUnknown) }, compiledReasonMLAGPending, "no connected switchlet"),
		Entry("a generation that is not applied", func() {
			status(a, func(sc *api.SwitchConfig) { sc.Status.AppliedGeneration-- })
		}, compiledReasonMLAGPending, "once the switch applied the rest"),
	)

	It("releases MLAG as a generation without other changes", func() {
		checking()
		report(a)
		report(b)
		vrf := &api.SwitchVRF{ObjectMeta: metav1.ObjectMeta{Name: a + "-vrf"}, Spec: api.SwitchVRFSpec{
			NetworkResourceSpec: api.NetworkResourceSpec{SwitchRef: api.NetworkSwitchReference{Name: a}, ManagementPolicy: api.NetworkManagementPolicyManage}, Name: "VrfA"}}
		Expect(k8sClient.Create(ctx, vrf)).To(Succeed())
		compile()
		sc := config(a)
		Expect(sc.Spec.VRFs).To(HaveLen(1))
		Expect(sc.Spec.MLAG.Mode).To(Equal(api.SwitchConfigMLAGCheckOnly))
		apply(a)
		compile()
		Expect(mode(a)).To(Equal(api.SwitchConfigMLAGApply))
	})

	DescribeTable("keeps a released section when",
		func(change func(), mismatch string) {
			checking()
			release()
			ga, gb := config(a).Generation, config(b).Generation
			spec := config(a).Spec.MLAG
			change()
			// A restarted manager knows only the API objects.
			r = &SwitchConfigReconciler{Client: k8sClient, APIReader: k8sClient}
			compile()
			Expect(config(a).Generation).To(Equal(ga))
			Expect(config(a).Spec.MLAG).To(Equal(spec))
			c := compiled(mlagA)
			if mismatch == "" {
				Expect(config(b).Generation).To(Equal(gb))
				Expect(c.Status).To(Equal(metav1.ConditionTrue))
				return
			}
			Expect(c).To(And(HaveField("Status", metav1.ConditionFalse), HaveField("Reason", compiledReasonMLAGMismatch), HaveField("Message", And(ContainSubstring(mismatch), ContainSubstring("The switch keeps MLAG domain 1")))))
			got := &api.SwitchMLAG{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(mlagA), got)).To(Succeed())
			Expect(meta.IsStatusConditionTrue(got.Status.Conditions, ConditionApplied)).To(BeTrue(), "its configuration is still in the applied generation")
		},
		Entry("the reports are old", func() { report(a, aged(time.Hour)); report(b, aged(time.Hour)) }, ""),
		Entry("the reports are gone or not eligible", func() {
			status(a, func(sc *api.SwitchConfig) { sc.Status.MLAG = nil })
			report(b, func(s *api.SwitchConfigMLAGStatus) { s.Eligible, s.Reason = false, "PeerUnreachable" })
		}, ""),
		Entry("the switchlets are disconnected", func() { connect(a, metav1.ConditionFalse); connect(b, metav1.ConditionUnknown) }, ""),
		Entry("the annotation is lost", func() {
			for _, name := range []string{a, b} {
				sc := config(name)
				sc.Annotations = nil
				Expect(k8sClient.Update(ctx, sc)).To(Succeed())
			}
		}, ""),
		Entry("the peer's addresses change", func() { edit(mlagB, func(s *api.SwitchMLAGSpec) { s.LocalAddress = "192.0.2.77" }) }, "192.0.2.77"),
		Entry("the peer's SwitchMLAG is deleted", func() { Expect(k8sClient.Delete(ctx, mlagB)).To(Succeed()) }, "has no SwitchMLAG"),
		Entry("the peer Switch is deleted", func() {
			Expect(k8sClient.Delete(ctx, &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: b}})).To(Succeed())
		}, "does not exist"),
		Entry("the peer moves to push delivery", func() {
			sw := &api.Switch{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Name: b}, sw)).To(Succeed())
			sw.Spec.ConfigDelivery = api.ConfigDeliveryPush
			Expect(k8sClient.Update(ctx, sw)).To(Succeed())
		}, "delivered by push"),
	)

	It("keeps the released section while its own SwitchMLAG does not match or is ambiguous", func() {
		checking()
		release()
		spec := config(a).Spec.MLAG
		second, _ := mlagSpecPair(a, b)
		second.Name, second.Spec.DomainID, second.Spec.PeerLink = "0-"+a, 7, "PortChannel101"
		Expect(k8sClient.Create(ctx, second)).To(Succeed())
		compile()
		Expect(config(a).Spec.MLAG).To(Equal(spec))
		Expect(k8sClient.Delete(ctx, second)).To(Succeed())

		edit(mlagA, func(s *api.SwitchMLAGSpec) { s.KeepaliveInterval = 5 })
		compile()
		Expect(config(a).Spec.MLAG).To(Equal(spec))
		Expect(mode(b)).To(Equal(api.SwitchConfigMLAGApply))
		got := &api.SwitchMLAG{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(mlagA), got)).To(Succeed())
		Expect(meta.IsStatusConditionTrue(got.Status.Conditions, ConditionApplied)).To(BeFalse(), "the changed spec is not what the switch applied")
	})

	It("checks a changed pair again and returns to the applied section when it stops matching", func() {
		checking()
		release()
		released := config(a).Spec.MLAG

		By("checking the changed pair, with the old section recorded")
		edit(mlagB, func(s *api.SwitchMLAGSpec) { s.Members = append(s.Members, "PortChannel30") })
		compile()
		for _, name := range []string{a, b} {
			sc := config(name)
			Expect(sc.Spec.MLAG.Mode).To(Equal(api.SwitchConfigMLAGCheckOnly))
			Expect(sc.Spec.MLAG.CheckID).NotTo(Equal(released.CheckID))
			Expect(sc.Annotations[switchConfigMLAGAnnotation]).To(ContainSubstring(released.CheckID))
		}
		Expect(compiled(mlagA).Message).To(ContainSubstring("The switch keeps MLAG domain 1 as it was applied before the change"))

		By("not releasing on the reports of the old pair")
		apply(a, b)
		report(a, func(s *api.SwitchConfigMLAGStatus) { s.CheckID = released.CheckID })
		report(b, func(s *api.SwitchConfigMLAGStatus) { s.CheckID = released.CheckID })
		compile()
		Expect(mode(a)).To(Equal(api.SwitchConfigMLAGCheckOnly))

		By("putting the applied section back when the pair stops matching")
		edit(mlagB, func(s *api.SwitchMLAGSpec) { s.PeerAddress = "192.0.2.99" })
		compile()
		Expect(config(a).Spec.MLAG).To(Equal(released))
		apply(a, b)
		compile()

		By("releasing the changed pair in order")
		edit(mlagB, func(s *api.SwitchMLAGSpec) { s.PeerAddress = "192.0.2.1" })
		compile()
		Expect(mode(a)).To(Equal(api.SwitchConfigMLAGCheckOnly))
		apply(a, b)
		release()
		Expect(config(b).Spec.MLAG.Members).To(HaveLen(3))
	})

	It("removes the section with its own SwitchMLAG, and the peer keeps its own", func() {
		checking()
		release()
		Expect(k8sClient.Delete(ctx, mlagA)).To(Succeed())
		compile()
		sc := config(a)
		Expect(sc.Spec.MLAG).To(BeNil())
		Expect(sc.Annotations).NotTo(HaveKey(switchConfigMLAGAnnotation))
		Expect(mode(b)).To(Equal(api.SwitchConfigMLAGApply))
		Expect(compiled(mlagB)).To(HaveField("Reason", compiledReasonMLAGMismatch))
	})

	It("takes a rolled back release back to a check, on both switches, until the pair is replaced", func() {
		checking()
		id := config(a).Spec.MLAG.CheckID
		report(a)
		report(b)
		compile()
		Expect(mode(a)).To(Equal(api.SwitchConfigMLAGApply))
		status(a, func(sc *api.SwitchConfig) {
			sc.Status.FailedGeneration = sc.Generation
			meta.SetStatusCondition(&sc.Status.Conditions, metav1.Condition{Type: api.SwitchConfigConditionConfigured, Status: metav1.ConditionFalse, Reason: "RolledBack", Message: "peer route lost"})
		})
		compile()
		sc := config(a)
		Expect(sc.Spec.MLAG).To(And(HaveField("Mode", api.SwitchConfigMLAGCheckOnly), HaveField("CheckID", id)), "the MLAG must not fail other changes of the switch")
		Expect(compiled(mlagA)).To(And(HaveField("Reason", compiledReasonMLAGRolledBack), HaveField("Message", ContainSubstring("peer route lost"))))

		By("not trying again, however good the reports are")
		apply(a)
		report(a)
		report(b)
		r = &SwitchConfigReconciler{Client: k8sClient, APIReader: k8sClient}
		compile()
		Expect(mode(a)).To(Equal(api.SwitchConfigMLAGCheckOnly))
		Expect(mode(b)).To(Equal(api.SwitchConfigMLAGCheckOnly))
		Expect(compiled(mlagB)).To(And(HaveField("Reason", compiledReasonMLAGWaiting), HaveField("Message", ContainSubstring("rolled it back"))))

		By("writing no section when the pair then stops matching: nothing was ever applied")
		edit(mlagB, func(s *api.SwitchMLAGSpec) { s.PeerAddress = "192.0.2.99" })
		compile()
		Expect(mode(a)).To(BeEquivalentTo("none"))
		edit(mlagB, func(s *api.SwitchMLAGSpec) { s.PeerAddress = "192.0.2.1" })

		By("releasing again once the SwitchMLAG was replaced")
		Expect(k8sClient.Delete(ctx, mlagA)).To(Succeed())
		compile()
		mlagA, _ = mlagSpecPair(a, b)
		Expect(k8sClient.Create(ctx, mlagA)).To(Succeed())
		compile()
		apply(a, b)
		release()
	})

	It("keeps an applied section when a later generation rolls back", func() {
		checking()
		release()
		vrf := &api.SwitchVRF{ObjectMeta: metav1.ObjectMeta{Name: a + "-vrf"}, Spec: api.SwitchVRFSpec{
			NetworkResourceSpec: api.NetworkResourceSpec{SwitchRef: api.NetworkSwitchReference{Name: a}, ManagementPolicy: api.NetworkManagementPolicyManage}, Name: "VrfA"}}
		Expect(k8sClient.Create(ctx, vrf)).To(Succeed())
		compile()
		status(a, func(sc *api.SwitchConfig) { sc.Status.FailedGeneration = sc.Generation })
		compile()
		Expect(mode(a)).To(Equal(api.SwitchConfigMLAGApply))
		Expect(mode(b)).To(Equal(api.SwitchConfigMLAGApply))
	})

	It("checks a reprovisioned switch like a new one", func() {
		checking()
		release()
		report(a)
		sw := &api.Switch{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: a}, sw)).To(Succeed())
		sw.Spec.ProvisioningGeneration++
		Expect(k8sClient.Update(ctx, sw)).To(Succeed())
		compile()
		apply(a)
		compile()
		Expect(mode(a)).To(Equal(api.SwitchConfigMLAGCheckOnly), "the report is of the switch before")
		Expect(mode(b)).To(Equal(api.SwitchConfigMLAGApply))
		report(a, aged(-5*time.Second))
		compile()
		Expect(mode(a)).To(Equal(api.SwitchConfigMLAGApply))
	})
})

// Both switches of a pair converge through the watches alone, driven by
// switchlets that only see their own SwitchConfig, and the two compilations
// then stop waking each other.
func TestMLAGPairConvergesThroughWatches(t *testing.T) {
	enableSwitchletDelivery(t, true)
	env := &envtest.Environment{CRDDirectoryPaths: []string{filepath.Join("..", "..", "config", "crd", "bases")}, ErrorIfCRDPathMissing: true, BinaryAssetsDirectory: getFirstFoundEnvTestBinaryDir()}
	if env.BinaryAssetsDirectory == "" && os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("envtest binaries not found")
	}
	cfg, err := env.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = env.Stop() })
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = api.AddToScheme(scheme)
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	create := func(objs ...client.Object) {
		t.Helper()
		for _, o := range objs {
			if err := c.Create(ctx, o); err != nil {
				t.Fatal(err)
			}
		}
	}
	mlagA, mlagB := mlagSpecPair("leaf-a", "leaf-b")
	create(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: api.SwitchConfigNamespace}},
		&api.Switch{ObjectMeta: metav1.ObjectMeta{Name: "leaf-a"}, Spec: api.SwitchSpec{ConfigDelivery: api.ConfigDeliverySwitchlet}},
		&api.Switch{ObjectMeta: metav1.ObjectMeta{Name: "leaf-b"}, Spec: api.SwitchSpec{ConfigDelivery: api.ConfigDeliverySwitchlet}},
		mlagA, mlagB)

	mgr, err := ctrl.NewManager(cfg, ctrl.Options{Scheme: scheme, Metrics: metricsserver.Options{BindAddress: "0"}, Controller: ctrlconfig.Controller{SkipNameValidation: ptrTo(true)}})
	if err != nil {
		t.Fatal(err)
	}
	if err := (&SwitchConfigReconciler{Client: mgr.GetClient(), Delivery: &SwitchConfigDelivery{Network: NetworkReconciler{}}}).SetupWithManager(mgr); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { defer close(done); _ = mgr.Start(ctx) }()
	defer func() { cancel(); <-done }()

	get := func(name string) *api.SwitchConfig {
		sc := &api.SwitchConfig{}
		if err := c.Get(ctx, client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: name}, sc); err != nil {
			return nil
		}
		return sc
	}
	order := []string{}
	step := func(name string) {
		sc := get(name)
		if sc == nil {
			return
		}
		old := sc.DeepCopy()
		sc.Status.Driver = &api.SwitchConfigDriverStatus{Name: "test", Capabilities: []string{api.SwitchConfigCapabilityMLAG}}
		if m := sc.Spec.MLAG; m != nil && m.Mode == api.SwitchConfigMLAGApply && sc.Status.AppliedGeneration != sc.Generation {
			order = append(order, name)
		}
		sc.Status.AppliedGeneration = sc.Generation
		if m := sc.Spec.MLAG; m != nil && m.Mode == api.SwitchConfigMLAGCheckOnly && (sc.Status.MLAG == nil || sc.Status.MLAG.CheckID != m.CheckID) {
			sc.Status.MLAG = &api.SwitchConfigMLAGStatus{CheckID: m.CheckID, Eligible: true, Reason: api.SwitchConfigMLAGReasonEligible, CheckedAt: metav1.Now()}
		}
		if !strings.EqualFold(fmt.Sprint(old.Status), fmt.Sprint(sc.Status)) {
			_ = c.Status().Update(ctx, sc)
		}
	}
	released := func() bool {
		for _, name := range []string{"leaf-a", "leaf-b"} {
			if sc := get(name); sc == nil || !mlagReleased(sc) || !currentGenerationApplied(sc) {
				return false
			}
		}
		return true
	}
	connected := func(s metav1.ConditionStatus) {
		for _, name := range []string{"leaf-a", "leaf-b"} {
			// The compiler updates the Switch status too.
			for i := 0; ; i++ {
				sw := &api.Switch{}
				err := c.Get(ctx, client.ObjectKey{Name: name}, sw)
				if err == nil {
					meta.SetStatusCondition(&sw.Status.Conditions, metav1.Condition{Type: api.SwitchConditionSwitchletConnected, Status: s, Reason: "Test"})
					err = c.Status().Update(ctx, sw)
				}
				if err == nil {
					break
				}
				if i == 20 {
					t.Fatal(err)
				}
				time.Sleep(50 * time.Millisecond)
			}
		}
	}
	until := func(what string, cond func() bool) {
		t.Helper()
		// Well below mlagReleaseRetry: only the watches can be this fast.
		for deadline := time.Now().Add(20 * time.Second); !cond(); time.Sleep(100 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting until %s", what)
			}
			step("leaf-a")
			step("leaf-b")
		}
	}
	until("both sides report their check", func() bool {
		a, b := get("leaf-a"), get("leaf-b")
		return a != nil && b != nil && a.Status.MLAG != nil && b.Status.MLAG != nil
	})
	time.Sleep(time.Second)
	if released() {
		t.Fatal("released without connected switchlets")
	}
	connected(metav1.ConditionTrue)
	until("both sides are released", released)
	if fmt.Sprint(order) != "[leaf-a leaf-b]" {
		t.Fatalf("applied in the order %v", order)
	}

	// Quiet afterwards, also when the connection goes.
	connected(metav1.ConditionFalse)
	time.Sleep(time.Second)
	versions := func() (out []string) {
		sw, m := &api.Switch{}, &api.SwitchMLAG{}
		for _, name := range []string{"leaf-a", "leaf-b"} {
			_ = c.Get(ctx, client.ObjectKey{Name: name}, sw)
			_ = c.Get(ctx, client.ObjectKey{Name: name + "-mlag"}, m)
			out = append(out, get(name).ResourceVersion, sw.ResourceVersion, m.ResourceVersion)
		}
		return out
	}
	before := versions()
	time.Sleep(3 * time.Second)
	if after := versions(); fmt.Sprint(before) != fmt.Sprint(after) {
		t.Fatalf("the compilations keep writing: %v, then %v", before, after)
	}

	// A change of one side reaches the other.
	if err := c.Get(ctx, client.ObjectKeyFromObject(mlagB), mlagB); err != nil {
		t.Fatal(err)
	}
	mlagB.Spec.LocalAddress = "192.0.2.77"
	if err := c.Update(ctx, mlagB); err != nil {
		t.Fatal(err)
	}
	until("the other side reports the mismatch", func() bool {
		m := &api.SwitchMLAG{}
		if err := c.Get(ctx, client.ObjectKeyFromObject(mlagA), m); err != nil {
			return false
		}
		cond := meta.FindStatusCondition(m.Status.Conditions, ConditionCompiled)
		return cond != nil && cond.Reason == compiledReasonMLAGMismatch
	})
	if !released() {
		t.Fatal("the released section was taken back")
	}
}
