// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	agentclient "github.com/kubermatic-labs/sonic-operator/internal/agent/agent_client/client"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	switchutil "github.com/kubermatic-labs/sonic-operator/internal/switch_util"
)

// A deleted Subnet takes its ports off the switch through the delivery
// before it gives them up (#138).
var _ = Describe("A deleted Subnet with SwitchConfig delivery", func() {
	BeforeEach(ensureSwitchConfigNamespace)

	type env struct {
		sw, subnet, vlan string
		agent            *inflightVLANAgent
		reconcile        func() ctrl.Result
		deliver          func()
		get              func() *api.SwitchVLAN
	}
	setup := func(n int) env {
		GinkgoHelper()
		e := env{sw: fmt.Sprintf("drain-leaf-%d", n), subnet: fmt.Sprintf("drain-a%d", n)}
		vpc := fmt.Sprintf("drain-vpc-%d", n)
		Expect(k8sClient.Create(ctx, &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: e.sw, Labels: map[string]string{vpc: "y"}},
			Spec: api.SwitchSpec{Management: api.Management{Host: fmt.Sprintf("198.51.100.%d", 60+n), Port: "50051"}}})).To(Succeed())
		Expect(k8sClient.Create(ctx, &api.SwitchVXLANTunnel{ObjectMeta: metav1.ObjectMeta{Name: e.sw + "-vtep"},
			Spec: api.SwitchVXLANTunnelSpec{NetworkResourceSpec: api.NetworkResourceSpec{SwitchRef: api.NetworkSwitchReference{Name: e.sw}, ManagementPolicy: api.NetworkManagementPolicyManage},
				Name: "vtep", SourceAddress: api.RedundancyIPv4(fmt.Sprintf("10.255.249.%d", n)), EVPNNVO: "nvo"}})).To(Succeed())
		c := &IntentCompiler{Client: k8sClient, APIReader: k8sClient, VLANMin: 3950, VLANMax: 3959, VNIMin: 7903950, VNIMax: 7903959, RouteTargetASN: 65000, DeliverThroughSwitchConfig: true}
		Expect(c.Validate()).To(Succeed())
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
		e.reconcile()
		e.reconcile()
		e.vlan = intentObjectName("subnet", e.subnet, e.sw)
		e.get = func() *api.SwitchVLAN {
			GinkgoHelper()
			v := &api.SwitchVLAN{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Name: e.vlan}, v)).To(Succeed())
			return v
		}
		e.agent = &inflightVLANAgent{vlans: map[uint32]*agent.VLAN{}, switchConfigTestAgent: &switchConfigTestAgent{networkTestAgent: &networkTestAgent{current: &agent.NetworkResult{Observed: json.RawMessage(`{"present":false}`)}}}}
		//nolint:unparam // The signature of NetworkReconciler.NewAgentClient.
		newAgent := func(context.Context, client.Reader, *corev1.LocalObjectReference, string) (agentclient.SwitchAgentClient, error) {
			return e.agent, nil
		}
		r := &SwitchConfigReconciler{Client: k8sClient, APIReader: k8sClient, Delivery: &SwitchConfigDelivery{ConfirmInterval: time.Millisecond, Network: NetworkReconciler{Client: k8sClient, APIReader: k8sClient, AllowNetworkConfig: true, NewAgentClient: newAgent}}}
		e.deliver = func() {
			GinkgoHelper()
			for range 3 {
				_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: e.sw}})
				Expect(err).NotTo(HaveOccurred())
			}
			_, err := (&SwitchVLANReconciler{Client: k8sClient, APIReader: k8sClient, DeliverThroughSwitchConfig: true, NewAgentClient: newAgent}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: e.vlan}})
			Expect(err).NotTo(HaveOccurred())
		}
		e.deliver()
		v := e.get()
		Expect(e.agent.vlans[v.Spec.VLANID].Members).To(HaveLen(1), "the port is on the switch")
		Expect(meta.IsStatusConditionTrue(v.Status.Conditions, "Ready")).To(BeTrue())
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
		e.deliver()
		Expect(e.agent.vlans[v.Spec.VLANID].Members).To(BeEmpty())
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
		e.deliver()
		e.agent.vlans[id].Members = []agent.VLANMember{{InterfaceName: "Ethernet2", TaggingMode: "untagged"}}
		_, err := (&SwitchVLANReconciler{Client: k8sClient, APIReader: k8sClient, DeliverThroughSwitchConfig: true, NewAgentClient: func(context.Context, client.Reader, *corev1.LocalObjectReference, string) (agentclient.SwitchAgentClient, error) {
			return e.agent, nil
		}}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: e.vlan}})
		Expect(err).NotTo(HaveOccurred())
		e.reconcile()
		v := e.get()
		Expect(metav1.GetControllerOf(v)).To(BeNil(), "released")
		Expect(v.Spec.Members).To(Equal([]api.SwitchVLANMember{{InterfaceName: "Ethernet2", TaggingMode: "untagged"}}), "the released SwitchVLAN holds the port")
		Expect(v.Annotations[IntentReleasedAnnotation]).NotTo(BeEmpty())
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
		before := switchutil.SwitchletDeliveryEnabled()
		switchutil.EnableSwitchletDelivery(true)
		DeferCleanup(func() { switchutil.EnableSwitchletDelivery(before) })
		const name, vpc, net = "drain-leaf-4", "drain-vpc-4", "drain-a4"
		Expect(k8sClient.Create(ctx, &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{vpc: "y"}},
			Spec: api.SwitchSpec{MacAddress: "aa:bb:cc:00:04:04", SerialNumber: "SN-drain-4", ProvisioningGeneration: 1, ConfigDelivery: api.ConfigDeliverySwitchlet}})).To(Succeed())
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
			Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: name}, sc)).To(Succeed())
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
