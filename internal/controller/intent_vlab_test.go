// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/yaml"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

// The manifests of the lab scenario 056-two-tenant-intent, compiled for both
// of its switches: what the lab expects is checked here without a lab.
var _ = Describe("Lab scenario 056-two-tenant-intent", func() {
	BeforeEach(ensureSwitchConfigNamespace)

	// create creates the objects of a manifest with strict field validation.
	create := func(file string, values map[string]string) {
		GinkgoHelper()
		data, err := os.ReadFile(filepath.Join("..", "..", "test", "vlab", "manifests", file))
		Expect(err).NotTo(HaveOccurred())
		expanded := os.Expand(string(data), func(name string) string {
			if name == "..." { // the head comment
				return ""
			}
			v, ok := values[name]
			Expect(ok).To(BeTrue(), "%s: no value for %s", file, name)
			return v
		})
		decoder := yaml.NewYAMLOrJSONDecoder(bytes.NewBufferString(expanded), 4096)
		for {
			obj := &unstructured.Unstructured{}
			if err := decoder.Decode(obj); errors.Is(err, io.EOF) {
				return
			} else {
				Expect(err).NotTo(HaveOccurred())
			}
			Expect(k8sClient.Create(ctx, obj, client.FieldValidation(metav1.FieldValidationStrict))).To(Succeed(), "%s %s", obj.GetKind(), obj.GetName())
		}
	}

	It("gives both switches both tenants, and takes one of them away again", func() {
		type node struct{ name, link, vtep, asn, portA, portB string }
		leaf := node{"vlab-056-leaf", "192.0.2.1", "198.51.100.56", "65156", "Ethernet120", "Ethernet124"}
		spine := node{"vlab-056-spine", "192.0.2.2", "198.51.100.57", "65157", "Ethernet112", "Ethernet116"}
		nodes := []node{leaf, spine}
		c := &IntentCompiler{Client: k8sClient, APIReader: k8sClient, VLANMin: 3960, VLANMax: 3969, VNIMin: 7903960, VNIMax: 7903969, RouteTargetASN: 65000}
		Expect(c.Validate()).To(Succeed())
		reconcile := func() {
			GinkgoHelper()
			for range 2 {
				for _, name := range []string{"vlab-056-a", "vlab-056-b"} {
					_, err := (&VPCReconciler{c}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: name}})
					Expect(err).NotTo(HaveOccurred())
					_, err = (&SubnetReconciler{c}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: name}})
					Expect(err).NotTo(HaveOccurred())
				}
			}
		}
		subnet := func(name string) *api.Subnet {
			GinkgoHelper()
			s := &api.Subnet{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, s)).To(Succeed())
			return s
		}

		switchlets := map[string]*fakeSwitchlet{}
		for i, n := range nodes {
			peer := nodes[1-i]
			Expect(k8sClient.Create(ctx, &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: n.name, Labels: map[string]string{"vlab.sonic.k8c.io/tenants": "vlab-056"}}})).To(Succeed())
			// The switchlet reported what it can do before the tenants exist.
			switchlets[n.name] = &fakeSwitchlet{name: n.name}
			switchlets[n.name].apply()
			create("056-fabric.yaml", map[string]string{"SWITCH": n.name, "PORT": "Ethernet0", "LINK": n.link, "VTEP": n.vtep, "ASN": n.asn,
				"PEER_LINK": peer.link, "PEER_VTEP": peer.vtep, "PEER_ASN": peer.asn})
		}
		create("056-tenants.yaml", map[string]string{"LEAF": leaf.name, "LEAF_PORT_A": leaf.portA, "LEAF_PORT_B": leaf.portB,
			"SPINE": spine.name, "SPINE_PORT_A": spine.portA, "SPINE_PORT_B": spine.portB})
		reconcile()

		a, b := subnet("vlab-056-a"), subnet("vlab-056-b")
		Expect(a.Status.VLANID).NotTo(Equal(b.Status.VLANID))
		Expect(a.Status.VNI).NotTo(Equal(b.Status.VNI))
		for _, n := range nodes {
			By("compiling " + n.name)
			sc := switchlets[n.name].compile()
			vlans := map[uint32]uint32{}
			for _, v := range sc.Spec.VLANs {
				Expect(v.L2VNI).NotTo(BeNil())
				vlans[v.ID] = v.L2VNI.VNI
			}
			Expect(vlans).To(Equal(map[uint32]uint32{a.Status.VLANID: a.Status.VNI, b.Status.VLANID: b.Status.VNI}))
			ports := map[string]uint32{}
			for _, p := range sc.Spec.Ports {
				if p.VLANs != nil {
					Expect(p.VLANs.Tagged).To(BeEmpty())
					ports[p.Name] = *p.VLANs.Untagged
				}
			}
			Expect(ports).To(Equal(map[string]uint32{n.portA: a.Status.VLANID, n.portB: b.Status.VLANID}))
			Expect(sc.Spec.VRFs).To(HaveLen(2))
			Expect(sc.Spec.VXLAN).NotTo(BeNil())
			Expect(sc.Spec.VXLAN.EVPNAdminState).To(BeEquivalentTo("Up"))
			Expect(sc.Spec.BGPPeers).To(HaveLen(1))
			Expect(sc.Spec.EVPNPeers).To(HaveLen(1))
			Expect(sc.Spec.EVPNPeers[0].AdminState).To(BeEquivalentTo("Up"))
			Expect(sc.Spec.EVPNPeers[0].ImportRouteTargets).To(ConsistOf(a.Status.RouteTarget, b.Status.RouteTarget))
			Expect(sc.Spec.EVPNPeers[0].ExportRouteTargets).To(ConsistOf(a.Status.RouteTarget, b.Status.RouteTarget))
			switchlets[n.name].apply()
		}
		reconcile()
		for _, name := range []string{"vlab-056-a", "vlab-056-b"} {
			vpc := &api.VPC{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, vpc)).To(Succeed())
			for _, conditions := range [][]metav1.Condition{subnet(name).Status.Conditions, vpc.Status.Conditions} {
				Expect(meta.IsStatusConditionTrue(conditions, api.IntentConditionCompiled)).To(BeTrue(), "%s %v", name, conditions)
				Expect(meta.IsStatusConditionTrue(conditions, api.IntentConditionApplied)).To(BeTrue(), "%s %v", name, conditions)
			}
			Expect(meta.FindStatusCondition(subnet(name).Status.Conditions, api.SubnetConditionGateway)).To(HaveField("Reason", intentReasonIRBNotSupported))
		}

		By("deleting tenant b: its ports go first, and nothing else changes")
		Expect(k8sClient.Delete(ctx, b)).To(Succeed())
		reconcile()
		for _, n := range nodes {
			before := switchlets[n.name].compile()
			Expect(before.Spec.VLANs).To(HaveLen(2), "the L2VNI stays while the ports leave")
			Expect(before.Spec.EVPNPeers[0].ImportRouteTargets).To(HaveLen(2), "the EVPN policy stays while the ports leave")
			switchlets[n.name].apply()
			Expect(switchlets[n.name].vlans[b.Status.VLANID]).To(BeEmpty())
			Expect(switchlets[n.name].vlans[a.Status.VLANID]).To(Equal([]string{n.portA}))
		}
		reconcile()
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(b), &api.Subnet{}))).To(BeTrue())

		By("then its L2VNI and route target, and tenant a keeps both")
		for _, n := range nodes {
			sc := switchlets[n.name].compile()
			Expect(sc.Spec.VLANs).To(HaveLen(1))
			Expect(sc.Spec.VLANs[0].L2VNI).To(HaveField("VNI", a.Status.VNI))
			Expect(sc.Spec.EVPNPeers[0].ImportRouteTargets).To(ConsistOf(a.Status.RouteTarget))
		}

		By("cleaning up as the scenario does: switches that leave the VPC release their VLANs at once")
		for _, n := range nodes {
			sw := &api.Switch{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Name: n.name}, sw)).To(Succeed())
			sw.Labels = nil
			Expect(k8sClient.Update(ctx, sw)).To(Succeed())
		}
		reconcile()
		Expect(k8sClient.Delete(ctx, subnet("vlab-056-a"))).To(Succeed())
		reconcile()
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(a), &api.Subnet{}))).To(BeTrue(), "the deleted Subnet waits for no switch")
		vlans := &api.SwitchVLANList{}
		Expect(k8sClient.List(ctx, vlans)).To(Succeed())
		var released []string
		for _, v := range vlans.Items {
			if by := v.Annotations[IntentReleasedByAnnotation]; by == "Subnet/vlab-056-a/"+string(a.UID) {
				released = append(released, v.Spec.SwitchRef.Name)
				Expect(k8sClient.Delete(ctx, &v)).To(Succeed())
				Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(&v), &api.SwitchVLAN{}))).To(BeTrue(), "no finalizer holds it")
			}
		}
		Expect(released).To(ConsistOf(leaf.name, spine.name))
	})
})
