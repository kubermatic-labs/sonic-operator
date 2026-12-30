// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

// fakeSwitchlet plays the switchlet of one switch as far as VLANs go: it
// applies the current generation of the SwitchConfig to a model of the switch
// and reports the membership it read back.
type fakeSwitchlet struct {
	name string
	// vlans are the members the switchlet added, foreign the ones that
	// somebody else did, which it never removes.
	vlans, foreign map[uint32][]string
	// before runs once between the read of a generation and its report.
	before func()
}

// compile runs the SwitchConfig compiler and returns what it wrote.
func (f *fakeSwitchlet) compile() *api.SwitchConfig {
	GinkgoHelper()
	for range 2 {
		_, err := (&SwitchConfigReconciler{Client: k8sClient, APIReader: k8sClient}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: f.name}})
		Expect(err).NotTo(HaveOccurred())
	}
	sc := &api.SwitchConfig{}
	Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: f.name}, sc)).To(Succeed())
	return sc
}

// apply compiles, applies the generation that was written, reports it, and
// lets the compiler copy the report to the objects.
func (f *fakeSwitchlet) apply() {
	GinkgoHelper()
	read := f.compile()
	if hook := f.before; hook != nil {
		f.before = nil
		hook()
	}
	f.vlans = map[uint32][]string{}
	for _, i := range read.Spec.Ports {
		if i.VLANs == nil {
			continue
		}
		if i.VLANs.Untagged != nil {
			f.vlans[*i.VLANs.Untagged] = append(f.vlans[*i.VLANs.Untagged], i.Name)
		}
		for _, r := range i.VLANs.Tagged {
			id, err := strconv.ParseUint(string(r), 10, 32)
			Expect(err).NotTo(HaveOccurred(), "the specs use single VLANs")
			f.vlans[uint32(id)] = append(f.vlans[uint32(id)], i.Name)
		}
	}
	sc := &api.SwitchConfig{}
	Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(read), sc)).To(Succeed())
	g := read.Generation
	sc.Status = api.SwitchConfigStatus{AttemptedGeneration: g, AppliedGeneration: g,
		Driver: &api.SwitchConfigDriverStatus{Name: "sonic", Version: "test", Capabilities: []string{api.SwitchConfigCapabilityVLANOwnership}},
		VLANs:  &api.SwitchConfigVLANsStatus{Generation: g}}
	for _, t := range []string{api.SwitchConfigConditionConfigured, api.SwitchConfigConditionRunning, api.SwitchConfigConditionPersisted} {
		meta.SetStatusCondition(&sc.Status.Conditions, metav1.Condition{Type: t, Status: metav1.ConditionTrue, ObservedGeneration: g, Reason: "Test"})
	}
	for _, v := range read.Spec.VLANs {
		item := api.SwitchConfigVLANStatus{ID: v.ID}
		for _, port := range slices.Concat(f.vlans[v.ID], f.foreign[v.ID]) {
			item.Members = append(item.Members, api.SwitchVLANObservedMember{InterfaceName: port, TaggingMode: "untagged"})
		}
		sc.Status.VLANs.Items = append(sc.Status.VLANs.Items, item)
	}
	Expect(k8sClient.Status().Update(ctx, sc)).To(Succeed())
	f.compile()
}

// A deleted Subnet takes its ports off the switch through the delivery
// before it gives them up (#138).
var _ = Describe("A deleted Subnet whose ports the switchlet removes", func() {
	BeforeEach(ensureSwitchConfigNamespace)

	type env struct {
		sw, subnet, vlan string
		switchlet        *fakeSwitchlet
		reconcile        func() ctrl.Result
		get              func() *api.SwitchVLAN
		compiler         *IntentCompiler
	}
	// tooLarge is a SwitchConfig compiler that writes nothing, because every
	// SwitchConfig is above its budget.
	tooLarge := func() *SwitchConfigReconciler {
		return &SwitchConfigReconciler{Client: k8sClient, APIReader: k8sClient, SizeBudget: 1}
	}
	setup := func(n int) env {
		GinkgoHelper()
		e := env{sw: fmt.Sprintf("drain-leaf-%d", n), subnet: fmt.Sprintf("drain-a%d", n)}
		vpc := fmt.Sprintf("drain-vpc-%d", n)
		Expect(k8sClient.Create(ctx, &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: e.sw, Labels: map[string]string{vpc: "y"}},
			Spec: api.SwitchSpec{}})).To(Succeed())
		Expect(k8sClient.Create(ctx, &api.SwitchVXLANTunnel{ObjectMeta: metav1.ObjectMeta{Name: e.sw + "-vtep"},
			Spec: api.SwitchVXLANTunnelSpec{NetworkResourceSpec: api.NetworkResourceSpec{SwitchRef: api.NetworkSwitchReference{Name: e.sw}, ManagementPolicy: api.NetworkManagementPolicyManage},
				Name: "vtep", SourceAddress: api.RedundancyIPv4(fmt.Sprintf("10.255.249.%d", n)), EVPNNVO: "nvo"}})).To(Succeed())
		c := &IntentCompiler{Client: k8sClient, APIReader: k8sClient, VLANMin: 3950, VLANMax: 3959, VNIMin: 7903950, VNIMax: 7903959, RouteTargetASN: 65000}
		Expect(c.Validate()).To(Succeed())
		e.compiler = c
		Expect(k8sClient.Create(ctx, &api.VPC{ObjectMeta: metav1.ObjectMeta{Name: vpc}, Spec: api.VPCSpec{SwitchSelector: metav1.LabelSelector{MatchLabels: map[string]string{vpc: "y"}}}})).To(Succeed())
		_, err := (&VPCReconciler{c}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: vpc}})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Create(ctx, &api.Subnet{ObjectMeta: metav1.ObjectMeta{Name: e.subnet}, Spec: api.SubnetSpec{VPC: vpc, Prefix: api.NetworkPrefix(fmt.Sprintf("10.249.%d.0/24", n)),
			Attachments: []api.SubnetAttachment{{Switch: e.sw, InterfaceName: "Ethernet2"}}}})).To(Succeed())
		e.reconcile = func() ctrl.Result {
			GinkgoHelper()
			result, err := (&SubnetReconciler{c}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: e.subnet}})
			Expect(err).NotTo(HaveOccurred())
			return result
		}
		// The first apply reports what the switchlet can do.
		e.switchlet = &fakeSwitchlet{name: e.sw}
		e.switchlet.apply()
		e.reconcile()
		e.reconcile()
		e.vlan = intentObjectName("subnet", e.subnet, e.sw)
		e.get = func() *api.SwitchVLAN {
			GinkgoHelper()
			v := &api.SwitchVLAN{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Name: e.vlan}, v)).To(Succeed())
			return v
		}
		e.switchlet.apply()
		v := e.get()
		Expect(e.switchlet.vlans[v.Spec.VLANID]).To(HaveLen(1), "the port is on the switch")
		Expect(meta.IsStatusConditionTrue(v.Status.Conditions, ConditionApplied)).To(BeTrue())
		return e
	}
	subnet := func(name string) *api.Subnet {
		GinkgoHelper()
		s := &api.Subnet{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, s)).To(Succeed())
		return s
	}

	It("removes the ports through the delivery and gives them up once the switch confirmed it", func() {
		e := setup(1)
		Expect(k8sClient.Delete(ctx, subnet(e.subnet))).To(Succeed())

		By("emptying the SwitchVLAN and waiting for the switch")
		Expect(e.reconcile().RequeueAfter).To(BeNumerically(">", 0))
		Expect(e.reconcile().RequeueAfter).To(BeNumerically(">", 0))
		v := e.get()
		Expect(v.Spec.Members).To(BeEmpty())
		Expect(metav1.GetControllerOf(v)).NotTo(BeNil(), "not released")
		s := subnet(e.subnet)
		Expect(recordedVLANMembers(s)[e.sw]).To(HaveLen(1), "the port stays held while it is on the switch")
		Expect(meta.FindStatusCondition(s.Status.Conditions, api.IntentConditionCompiled)).To(HaveField("Reason", intentReasonPending))

		By("the switch confirms the removal and is read again")
		e.switchlet.apply()
		Expect(e.switchlet.vlans[v.Spec.VLANID]).To(BeEmpty())
		e.reconcile()
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKey{Name: e.vlan}, &api.SwitchVLAN{}))).To(BeTrue(), "nothing is left to hold")
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKey{Name: e.subnet}, &api.Subnet{}))).To(BeTrue())
	})

	It("keeps holding a port that the switch kept", func() {
		e := setup(2)
		id := e.get().Spec.VLANID
		Expect(k8sClient.Delete(ctx, subnet(e.subnet))).To(Succeed())
		e.reconcile()
		// The port was there before the operator managed the VLAN: Owned
		// does not remove it.
		e.switchlet.foreign = map[uint32][]string{id: {"Ethernet2"}}
		e.switchlet.apply()
		e.reconcile()
		v := e.get()
		Expect(metav1.GetControllerOf(v)).To(BeNil(), "released")
		Expect(v.Spec.Members).To(Equal([]api.SwitchVLANMember{{InterfaceName: "Ethernet2", TaggingMode: "untagged"}}), "the released SwitchVLAN holds the port")
		Expect(v.Annotations[IntentReleasedAnnotation]).NotTo(BeEmpty())
	})

	It("keeps waiting while a Secret of the switch cannot be read", func() {
		e := setup(5)
		secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: e.sw + "-snmp", Namespace: "default"}, Data: map[string][]byte{"community": []byte("marker")}}
		Expect(k8sClient.Create(ctx, secret)).To(Succeed())
		Expect(k8sClient.Create(ctx, &api.SwitchSystem{ObjectMeta: metav1.ObjectMeta{Name: e.sw + "-system"}, Spec: api.SwitchSystemSpec{
			NetworkResourceSpec: api.NetworkResourceSpec{SwitchRef: api.NetworkSwitchReference{Name: e.sw}, ManagementPolicy: api.NetworkManagementPolicyManage},
			SNMP:                &api.SystemSNMP{CommunitySecretRef: &api.HostSecretKeyReference{Namespace: "default", Name: secret.Name, Key: "community"}},
		}})).To(Succeed())
		e.switchlet.apply()
		Expect(k8sClient.Delete(ctx, subnet(e.subnet))).To(Succeed())
		Expect(e.reconcile().RequeueAfter).To(BeNumerically(">", 0))
		Expect(e.get().Spec.Members).To(BeEmpty())

		By("compiling the emptied SwitchVLAN while the Secret cannot be read")
		reader := interceptor.NewClient(watchClient(), interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*corev1.Secret); ok && key.Name == secret.Name {
				return context.DeadlineExceeded
			}
			return c.Get(ctx, key, obj, opts...)
		}})
		_, err := (&SwitchConfigReconciler{Client: k8sClient, APIReader: reader}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: e.sw}})
		Expect(err).To(HaveOccurred())
		v := e.get()
		Expect(meta.FindStatusCondition(v.Status.Conditions, ConditionCompiled)).To(And(
			HaveField("Reason", compiledReasonSecretReadFailed), HaveField("ObservedGeneration", v.Generation)))
		Expect(e.reconcile().RequeueAfter).To(BeNumerically(">", 0), "the Subnet waits")
		v = e.get()
		Expect(v.Spec.Members).To(BeEmpty(), "the port is not put back")
		Expect(metav1.GetControllerOf(v)).NotTo(BeNil(), "not released")
		Expect(recordedVLANMembers(subnet(e.subnet))[e.sw]).To(HaveLen(1), "the port stays held while it is on the switch")

		By("reading the Secret again")
		e.switchlet.apply()
		Expect(e.switchlet.vlans[v.Spec.VLANID]).To(BeEmpty(), "the port left the switch")
		e.reconcile()
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKey{Name: e.vlan}, &api.SwitchVLAN{}))).To(BeTrue(), "nothing is left to hold")
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKey{Name: e.subnet}, &api.Subnet{}))).To(BeTrue())
	})

	// Each of these holds the whole SwitchConfig back and says nothing about
	// the emptied SwitchVLAN.
	DescribeTable("keeps waiting while the whole SwitchConfig is held back", func(n int, reason string, hold func(e env) (*SwitchConfigReconciler, func())) {
		e := setup(n)
		Expect(k8sClient.Delete(ctx, subnet(e.subnet))).To(Succeed())
		Expect(e.reconcile().RequeueAfter).To(BeNumerically(">", 0))
		Expect(e.get().Spec.Members).To(BeEmpty())

		By("compiling the emptied SwitchVLAN while the SwitchConfig is held back")
		r, release := hold(e)
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: e.sw}})
		Expect(err).NotTo(HaveOccurred())
		v := e.get()
		Expect(meta.FindStatusCondition(v.Status.Conditions, ConditionCompiled)).To(And(
			HaveField("Status", metav1.ConditionFalse), HaveField("Reason", reason), HaveField("ObservedGeneration", v.Generation)))
		Expect(e.reconcile().RequeueAfter).To(BeNumerically(">", 0), "the Subnet waits")
		v = e.get()
		Expect(v.Spec.Members).To(BeEmpty(), "the port is not put back")
		Expect(metav1.GetControllerOf(v)).NotTo(BeNil(), "not released")
		s := subnet(e.subnet)
		Expect(recordedVLANMembers(s)[e.sw]).To(HaveLen(1), "the port stays held while it is on the switch")
		Expect(meta.FindStatusCondition(s.Status.Conditions, api.IntentConditionCompiled)).To(And(HaveField("Reason", intentReasonPending),
			HaveField("Message", And(ContainSubstring("held back: "+reason+": "), ContainSubstring("Fix the cause")))))

		By("ending the hold")
		release()
		e.switchlet.apply()
		Expect(meta.FindStatusCondition(e.get().Status.Conditions, api.SwitchVLANConditionHeld)).To(BeNil())
		Expect(e.switchlet.vlans[v.Spec.VLANID]).To(BeEmpty(), "the port left the switch")
		e.reconcile()
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKey{Name: e.vlan}, &api.SwitchVLAN{}))).To(BeTrue(), "nothing is left to hold")
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKey{Name: e.subnet}, &api.Subnet{}))).To(BeTrue())
	},
		Entry("above the size budget", 6, compiledReasonTooLarge, func(env) (*SwitchConfigReconciler, func()) {
			return tooLarge(), func() {}
		}),
		Entry("the switch's Secret belongs to somebody else", 7, compiledReasonSecretConflict, func(e env) (*SwitchConfigReconciler, func()) {
			key := client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: e.sw}
			own := func(change func(*corev1.Secret)) {
				GinkgoHelper()
				secret := &corev1.Secret{}
				Expect(k8sClient.Get(ctx, key, secret)).To(Succeed())
				change(secret)
				Expect(k8sClient.Update(ctx, secret)).To(Succeed())
			}
			var refs []metav1.OwnerReference
			own(func(s *corev1.Secret) { refs, s.OwnerReferences = s.OwnerReferences, nil })
			return &SwitchConfigReconciler{Client: k8sClient, APIReader: k8sClient}, func() {
				own(func(s *corev1.Secret) { s.OwnerReferences = refs })
			}
		}),
		Entry("the switch supports no schema version of the compiler", 8, compiledReasonUnsupportedSchema, func(e env) (*SwitchConfigReconciler, func()) {
			support := func(versions ...int32) {
				GinkgoHelper()
				sc := &api.SwitchConfig{}
				Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: e.sw}, sc)).To(Succeed())
				sc.Status.SupportedSchemaVersions = versions
				Expect(k8sClient.Status().Update(ctx, sc)).To(Succeed())
			}
			support(api.SwitchConfigSchemaVersion + 1)
			return &SwitchConfigReconciler{Client: k8sClient, APIReader: k8sClient}, func() { support() }
		}),
	)

	It("gives the port up when the switch confirmed the removal before the hold", func() {
		e := setup(9)
		Expect(k8sClient.Delete(ctx, subnet(e.subnet))).To(Succeed())
		e.reconcile()
		e.switchlet.apply()
		_, err := tooLarge().Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: e.sw}})
		Expect(err).NotTo(HaveOccurred())
		Expect(meta.IsStatusConditionTrue(e.get().Status.Conditions, ConditionCompiled)).To(BeFalse())
		e.reconcile()
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKey{Name: e.vlan}, &api.SwitchVLAN{}))).To(BeTrue(), "nothing is left to hold")
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKey{Name: e.subnet}, &api.Subnet{}))).To(BeTrue())
	})

	It("names a pause that was set after the emptied generation was written", func() {
		e := setup(11)
		Expect(k8sClient.Delete(ctx, subnet(e.subnet))).To(Succeed())
		e.reconcile()
		e.switchlet.compile()
		pause := func(paused bool) {
			GinkgoHelper()
			sw := &api.Switch{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Name: e.sw}, sw)).To(Succeed())
			sw.Spec.Paused = paused
			Expect(k8sClient.Update(ctx, sw)).To(Succeed())
		}
		message := func() string {
			GinkgoHelper()
			return meta.FindStatusCondition(subnet(e.subnet).Status.Conditions, api.IntentConditionCompiled).Message
		}
		Expect(e.reconcile().RequeueAfter).To(BeNumerically(">", 0))
		Expect(message()).NotTo(ContainSubstring("spec.paused"))
		pause(true)
		e.switchlet.compile()
		Expect(meta.FindStatusCondition(e.get().Status.Conditions, api.SwitchVLANConditionHeld)).To(BeNil(), "nothing new is held")
		Expect(e.reconcile().RequeueAfter).To(BeNumerically(">", 0), "the Subnet waits")
		Expect(message()).To(And(ContainSubstring("spec.paused"), ContainSubstring("Fix the cause")))
		pause(false)
		e.switchlet.apply()
		e.reconcile()
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKey{Name: e.subnet}, &api.Subnet{}))).To(BeTrue())
	})

	It("releases at the time limit while the SwitchConfig is held back, and says why the port is left", func() {
		e := setup(10)
		Expect(k8sClient.Delete(ctx, subnet(e.subnet))).To(Succeed())
		e.reconcile()
		_, err := tooLarge().Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: e.sw}})
		Expect(err).NotTo(HaveOccurred())
		Expect(e.reconcile().RequeueAfter).To(BeNumerically(">", 0), "the Subnet waits")
		e.compiler.drainTimeout = time.Nanosecond
		Expect(e.reconcile().RequeueAfter).To(BeZero())
		v := e.get()
		Expect(metav1.GetControllerOf(v)).To(BeNil(), "released")
		Expect(v.Spec.Members).To(HaveLen(1), "the released SwitchVLAN holds the port")
		Expect(v.Annotations[IntentReleasedAnnotation]).To(And(ContainSubstring("Remove the VLAN from the switch"),
			ContainSubstring("was held back while the Subnet was deleted"), ContainSubstring(compiledReasonTooLarge)))
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKey{Name: e.subnet}, &api.Subnet{}))).To(BeTrue())
	})

	It("releases as before when the switch is gone", func() {
		e := setup(3)
		Expect(k8sClient.Delete(ctx, &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: e.sw}})).To(Succeed())
		Expect(k8sClient.Delete(ctx, subnet(e.subnet))).To(Succeed())
		Expect(e.reconcile().RequeueAfter).To(BeZero())
		v := e.get()
		Expect(metav1.GetControllerOf(v)).To(BeNil(), "released at once")
		Expect(v.Spec.Members).To(HaveLen(1))
	})

	// A switch delivered by its switchlet (#140): the proof is the
	// switchlet's report in the SwitchConfig.
	It("gives a port up on the switchlet's report, and only on that of the applied generation", func() {
		const name, vpc, net = "drain-leaf-4", "drain-vpc-4", "drain-a4"
		Expect(k8sClient.Create(ctx, &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{vpc: "y"}},
			Spec: api.SwitchSpec{MacAddress: "aa:bb:cc:00:04:04", SerialNumber: "SN-drain-4", ProvisioningGeneration: 1}})).To(Succeed())
		Expect(k8sClient.Create(ctx, &api.SwitchVXLANTunnel{ObjectMeta: metav1.ObjectMeta{Name: name + "-vtep"},
			Spec: api.SwitchVXLANTunnelSpec{NetworkResourceSpec: api.NetworkResourceSpec{SwitchRef: api.NetworkSwitchReference{Name: name}, ManagementPolicy: api.NetworkManagementPolicyManage},
				Name: "vtep", SourceAddress: "10.255.249.4", EVPNNVO: "nvo"}})).To(Succeed())
		c := &IntentCompiler{Client: k8sClient, APIReader: k8sClient, VLANMin: 3950, VLANMax: 3959, VNIMin: 7903950, VNIMax: 7903959, RouteTargetASN: 65000}
		Expect(c.Validate()).To(Succeed())
		r := &SwitchConfigReconciler{Client: k8sClient, APIReader: k8sClient}
		compile := func() *api.SwitchConfig {
			GinkgoHelper()
			for range 2 {
				_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: name}})
				Expect(err).NotTo(HaveOccurred())
			}
			sc := &api.SwitchConfig{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: api.SwitchObjectName(name, 1)}, sc)).To(Succeed())
			return sc
		}
		reconcile := func() {
			GinkgoHelper()
			for range 2 {
				_, err := (&SubnetReconciler{c}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: net}})
				Expect(err).NotTo(HaveOccurred())
			}
		}
		// apply plays the switchlet. members is what it reports for every
		// VLAN of the SwitchConfig, as read for the generation reported.
		apply := func(reported func(int64) int64, members ...api.SwitchVLANObservedMember) {
			GinkgoHelper()
			sc := compile()
			now := metav1.Now()
			sc.Status = api.SwitchConfigStatus{AttemptedGeneration: sc.Generation, AppliedGeneration: sc.Generation,
				Driver: &api.SwitchConfigDriverStatus{Name: "sonic", Version: "test", Capabilities: []string{api.SwitchConfigCapabilityVLANOwnership}},
				VLANs:  &api.SwitchConfigVLANsStatus{Generation: reported(sc.Generation)}}
			for _, t := range []string{api.SwitchConfigConditionConfigured, api.SwitchConfigConditionRunning, api.SwitchConfigConditionPersisted} {
				sc.Status.Conditions = append(sc.Status.Conditions, metav1.Condition{Type: t, Status: metav1.ConditionTrue, ObservedGeneration: sc.Generation, Reason: "Test", LastTransitionTime: now})
			}
			for _, v := range sc.Spec.VLANs {
				sc.Status.VLANs.Items = append(sc.Status.VLANs.Items, api.SwitchConfigVLANStatus{ID: v.ID, Members: members})
			}
			Expect(k8sClient.Status().Update(ctx, sc)).To(Succeed())
			compile()
		}
		current := func(g int64) int64 { return g }
		port := api.SwitchVLANObservedMember{InterfaceName: "Ethernet2", TaggingMode: "untagged"}
		held := func() []api.SwitchVLANMember { GinkgoHelper(); return recordedVLANMembers(subnet(net))[name] }

		apply(current)
		Expect(k8sClient.Create(ctx, &api.VPC{ObjectMeta: metav1.ObjectMeta{Name: vpc}, Spec: api.VPCSpec{SwitchSelector: metav1.LabelSelector{MatchLabels: map[string]string{vpc: "y"}}}})).To(Succeed())
		_, err := (&VPCReconciler{c}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: vpc}})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Create(ctx, &api.Subnet{ObjectMeta: metav1.ObjectMeta{Name: net}, Spec: api.SubnetSpec{VPC: vpc, Prefix: "10.249.4.0/24",
			Attachments: []api.SubnetAttachment{{Switch: name, InterfaceName: "Ethernet2"}, {Switch: name, InterfaceName: "Ethernet3"}}}})).To(Succeed())
		reconcile()
		v := &api.SwitchVLAN{}
		key := client.ObjectKey{Name: intentObjectName("subnet", net, name)}
		Expect(k8sClient.Get(ctx, key, v)).To(Succeed())
		Expect(v.Spec.ReconcilePolicy).To(Equal(api.VLANReconcilePolicyOwned), "the switchlet reports that it removes members")
		apply(current, port, api.SwitchVLANObservedMember{InterfaceName: "Ethernet3", TaggingMode: "untagged"})
		Expect(held()).To(HaveLen(2))

		By("taking one attachment away")
		s := subnet(net)
		s.Spec.Attachments = s.Spec.Attachments[:1]
		Expect(k8sClient.Update(ctx, s)).To(Succeed())
		reconcile()
		Expect(k8sClient.Get(ctx, key, v)).To(Succeed())
		Expect(v.Spec.Members).To(HaveLen(1))
		Expect(held()).To(HaveLen(2), "the report is from before the removal")
		apply(func(g int64) int64 { return g - 1 }, port)
		reconcile()
		Expect(held()).To(HaveLen(2), "the report is of an earlier generation")
		apply(current, port)
		reconcile()
		Expect(held()).To(HaveLen(1))

		By("deleting the Subnet")
		Expect(k8sClient.Delete(ctx, subnet(net))).To(Succeed())
		reconcile()
		Expect(held()).To(HaveLen(1))
		apply(current)
		reconcile()
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKey{Name: net}, &api.Subnet{}))).To(BeTrue())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key, v))).To(BeTrue(), "nothing is left to hold")
	})
})
