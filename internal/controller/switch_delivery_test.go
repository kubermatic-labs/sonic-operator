// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/yaml"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

// managedByPush makes the Switch look like one that an earlier release
// configured by push: the field is not set, and the manager wrote a state.
func managedByPush(name string) {
	GinkgoHelper()
	sw := &api.Switch{}
	Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, sw)).To(Succeed())
	sw.Spec.ConfigDelivery = ""
	Expect(k8sClient.Update(ctx, sw)).To(Succeed())
	sw.Status.State = api.SwitchStateReady
	Expect(k8sClient.Status().Update(ctx, sw)).To(Succeed())
}

// A Switch that an earlier manager handled without the field was configured
// by push, whether its object was touched by a replace since or not. It is
// refused, never taken for a switchlet. Only a Switch no manager handled gets
// Switchlet.
func TestConfigDeliveryIsDeclaredOnce(t *testing.T) {
	const push = api.ConfigDelivery("Push")
	for _, tc := range []struct {
		name    string
		sw      api.Switch
		want    api.ConfigDelivery
		refused bool
	}{
		{name: "new", want: api.ConfigDeliverySwitchlet},
		{name: "new, enrollment opened its window first", want: api.ConfigDeliverySwitchlet,
			sw: api.Switch{Status: api.SwitchStatus{Enrollment: &api.SwitchEnrollmentStatus{ProvisioningGeneration: 1}}}},
		{name: "of an earlier release", refused: true,
			sw: api.Switch{ObjectMeta: metav1.ObjectMeta{Finalizers: []string{api.SwitchFinalizer}}, Status: api.SwitchStatus{State: api.SwitchStateReady}}},
		{name: "of an earlier release, without its status", refused: true,
			sw: api.Switch{ObjectMeta: metav1.ObjectMeta{Finalizers: []string{api.SwitchFinalizer}}}},
		{name: "of an earlier release, replaced without its finalizer", refused: true,
			sw: api.Switch{Status: api.SwitchStatus{State: api.SwitchStateFailed}}},
		{name: "of the release before, the field was removed", refused: true,
			sw: api.Switch{Status: api.SwitchStatus{State: api.SwitchStateReady, ConfigDelivery: push}}},
		{name: "a switchlet, the field was removed", want: api.ConfigDeliverySwitchlet,
			sw: api.Switch{Status: api.SwitchStatus{State: api.SwitchStateReady, ConfigDelivery: api.ConfigDeliverySwitchlet}}},
		{name: "explicit push", want: push, refused: true, sw: api.Switch{Spec: api.SwitchSpec{ConfigDelivery: push}}},
		{name: "explicit switchlet of an earlier release", want: api.ConfigDeliverySwitchlet,
			sw: api.Switch{ObjectMeta: metav1.ObjectMeta{Finalizers: []string{api.SwitchFinalizer}}, Spec: api.SwitchSpec{ConfigDelivery: api.ConfigDeliverySwitchlet}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := tc.sw
			s.Name, s.UID = "leaf", "switch-uid"
			c, r := deliveryReconciler(t, &s)
			got := &api.Switch{}
			for range 3 {
				if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(&s)}); err != nil {
					t.Fatal(err)
				}
				if err := c.Get(t.Context(), client.ObjectKeyFromObject(&s), got); err != nil {
					t.Fatal(err)
				}
				if got.Spec.ConfigDelivery != tc.want || len(got.Finalizers) != 1 || got.ManagedByPush() != tc.refused {
					t.Fatalf("configDelivery %q, want %q; managed by push %v; finalizers %v", got.Spec.ConfigDelivery, tc.want, got.ManagedByPush(), got.Finalizers)
				}
			}
			condition := meta.FindStatusCondition(got.Status.Conditions, api.SwitchConditionDeliverySupported)
			if tc.refused != (condition != nil && condition.Status == metav1.ConditionFalse && condition.Reason == reasonPushRemoved) || tc.refused != (got.Status.State == api.SwitchStateFailed) {
				t.Errorf("refused %v, but state %q, condition %+v", tc.refused, got.Status.State, condition)
			}
		})
	}
}

func TestPushIsRefusedWithOneEvent(t *testing.T) {
	s := &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: "leaf", UID: "switch-uid", Finalizers: []string{api.SwitchFinalizer}}, Spec: api.SwitchSpec{ConfigDelivery: "Push"}}
	c, r := deliveryReconciler(t, s)
	recorder := events.NewFakeRecorder(10)
	r.Recorder = recorder
	pass := func() {
		t.Helper()
		if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(s)}); err != nil {
			t.Fatal(err)
		}
	}
	pass()
	pass()
	if n := len(recorder.Events); n != 1 {
		t.Fatalf("%d events for a push switch, want 1", n)
	}
	if err := c.Get(t.Context(), client.ObjectKeyFromObject(s), s); err != nil {
		t.Fatal(err)
	}
	s.Spec.ConfigDelivery = api.ConfigDeliverySwitchlet
	if err := c.Update(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	pass()
	pass()
	if err := c.Get(t.Context(), client.ObjectKeyFromObject(s), s); err != nil {
		t.Fatal(err)
	}
	if meta.FindStatusCondition(s.Status.Conditions, api.SwitchConditionDeliverySupported) != nil {
		t.Error("the refusal of push stays on a switchlet switch")
	}
}

// The value Push that an earlier release stored is no longer valid. The API
// server still accepts updates that leave it alone, so the refusal can be
// reported on the object and the object can be deleted; it accepts no new
// Push, and the way to Switchlet is open.
func TestStoredPushAfterTheUpgrade(t *testing.T) {
	c, upgrade := olderCRD(t, "sonic.k8c.io_switches.yaml", func(root *apiextensionsv1.JSONSchemaProps) {
		for _, part := range []string{"spec", "status"} {
			allowValue(t, root, part, "configDelivery", "Push")
		}
	})
	s := &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: "leaf", Finalizers: []string{api.SwitchFinalizer}}, Spec: api.SwitchSpec{ConfigDelivery: "Push"}}
	if err := c.Create(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	s.Status.State, s.Status.ConfigDelivery = api.SwitchStateReady, "Push"
	if err := c.Status().Update(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	upgrade(func(name string) client.Object {
		return &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: api.SwitchSpec{ConfigDelivery: "Push"}}
	})

	r := &SwitchReconciler{Client: c, Scheme: c.Scheme(), APIReader: c}
	for range 2 {
		if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(s)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.Get(t.Context(), client.ObjectKeyFromObject(s), s); err != nil {
		t.Fatal(err)
	}
	if cond := meta.FindStatusCondition(s.Status.Conditions, api.SwitchConditionDeliverySupported); cond == nil || cond.Reason != reasonPushRemoved || s.Status.State != api.SwitchStateFailed {
		t.Fatalf("the refusal is not on the object: %+v", s.Status)
	}
	s.Labels = map[string]string{"edited": "yes"}
	if err := c.Update(t.Context(), s); err != nil {
		t.Fatalf("an edit that leaves the value alone: %v", err)
	}
	moved := s.DeepCopy()
	moved.Spec.ConfigDelivery = api.ConfigDeliverySwitchlet
	if err := c.Update(t.Context(), moved); err != nil {
		t.Fatalf("to Switchlet: %v", err)
	}
	moved.Spec.ConfigDelivery = "Push"
	if err := c.Update(t.Context(), moved); !apierrors.IsInvalid(err) {
		t.Fatalf("back to Push: %v", err)
	}
	if err := c.Delete(t.Context(), moved); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(s)}); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(t.Context(), client.ObjectKeyFromObject(s), s); !apierrors.IsNotFound(err) {
		t.Fatalf("not deleted: %v", err)
	}
}

// The same for a SwitchVLAN with the removed reconcile policy: it can be
// reported on, released and deleted.
func TestStoredAuthoritativeVLANAfterTheUpgrade(t *testing.T) {
	c, upgrade := olderCRD(t, "sonic.k8c.io_switchvlans.yaml", func(root *apiextensionsv1.JSONSchemaProps) {
		allowValue(t, root, "spec", "reconcilePolicy", "Authoritative")
	})
	v := schemaVLAN()
	v.ObjectMeta = metav1.ObjectMeta{Name: "v100", Finalizers: []string{vlanAuthorityFinalizer}}
	v.Spec.ReconcilePolicy = "Authoritative"
	if err := c.Create(t.Context(), v); err != nil {
		t.Fatal(err)
	}
	upgrade(func(name string) client.Object {
		n := schemaVLAN()
		n.Name, n.Spec.ReconcilePolicy = name, "Authoritative"
		return n
	})
	if err := c.Get(t.Context(), client.ObjectKeyFromObject(v), v); err != nil {
		t.Fatal(err)
	}
	if !v.Authoritative() {
		t.Fatalf("the stored policy is lost: %+v", v.Spec)
	}
	meta.SetStatusCondition(&v.Status.Conditions, metav1.Condition{Type: conditionReady, Status: metav1.ConditionUnknown, Reason: vlanReasonSwitchletAuthorityPending})
	if err := c.Status().Update(t.Context(), v); err != nil {
		t.Fatalf("a report on the object: %v", err)
	}
	if err := c.Delete(t.Context(), v); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(t.Context(), client.ObjectKeyFromObject(v), v); err != nil {
		t.Fatal(err)
	}
	v.Finalizers = nil
	if err := c.Update(t.Context(), v); err != nil {
		t.Fatalf("removing the finalizer: %v", err)
	}
	if err := c.Get(t.Context(), client.ObjectKeyFromObject(v), v); !apierrors.IsNotFound(err) {
		t.Fatalf("not deleted: %v", err)
	}
}

func schemaVLAN() *api.SwitchVLAN {
	return &api.SwitchVLAN{Spec: api.SwitchVLANSpec{
		SwitchRef: api.SwitchVLANReference{Name: "leaf"}, VLANID: 100,
		ManagementPolicy: api.VLANManagementPolicyManage,
		Members:          []api.SwitchVLANMember{{InterfaceName: "Ethernet0", TaggingMode: "untagged"}},
	}}
}

// A SwitchArtifact with files for push delivery loses its files with the
// upgrade of the CRD. It says so, and can be deleted.
func TestStoredFileArtifactAfterTheUpgrade(t *testing.T) {
	c, upgrade := olderCRD(t, "sonic.k8c.io_switchartifacts.yaml", func(root *apiextensionsv1.JSONSchemaProps) {
		spec := root.Properties["spec"]
		if len(spec.XValidations) != 1 {
			t.Fatalf("the rules of the spec: %+v", spec.XValidations)
		}
		spec.XValidations = nil
		root.Properties["spec"] = spec
	})
	artifact := func(name string) *api.SwitchArtifact {
		return &api.SwitchArtifact{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: metav1.NamespaceDefault}, Spec: api.SwitchArtifactSpec{SwitchName: "leaf", ManagementPolicy: "Manage"}}
	}
	a := artifact("site-files")
	if err := c.Create(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	upgrade(func(name string) client.Object { return artifact(name) })
	r := &ArtifactReconciler{Client: c, APIReader: c, AllowSwitchletUpgrades: true}
	for range 2 {
		if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.Get(t.Context(), client.ObjectKeyFromObject(a), a); err != nil {
		t.Fatal(err)
	}
	if cond := meta.FindStatusCondition(a.Status.Conditions, "Ready"); cond == nil || cond.Reason != reasonPushRemoved || cond.Status != metav1.ConditionFalse {
		t.Fatalf("the refusal is not on the object: %+v", a.Status)
	}
	if err := c.Delete(t.Context(), a); err != nil {
		t.Fatal(err)
	}
}

// allowValue adds a value that this release removed to the enum of a field.
func allowValue(t *testing.T, root *apiextensionsv1.JSONSchemaProps, part, field, value string) {
	t.Helper()
	p := root.Properties[part].Properties[field]
	raw := []byte(strconv.Quote(value))
	if len(p.Enum) == 0 || slices.ContainsFunc(p.Enum, func(j apiextensionsv1.JSON) bool { return bytes.Equal(j.Raw, raw) }) {
		t.Fatalf("%s.%s has the values %v", part, field, p.Enum)
	}
	p.Enum = append(p.Enum, apiextensionsv1.JSON{Raw: raw})
	root.Properties[part].Properties[field] = p
}

// olderCRD starts an API server with one CRD of this release, changed by older
// to what an earlier release shipped. upgrade installs the shipped CRD and
// returns once the objects of rejected are refused.
func olderCRD(t *testing.T, file string, older func(root *apiextensionsv1.JSONSchemaProps)) (client.Client, func(rejected func(name string) client.Object)) {
	t.Helper()
	env := &envtest.Environment{BinaryAssetsDirectory: getFirstFoundEnvTestBinaryDir()}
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
	_ = apiextensionsv1.AddToScheme(scheme)
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join("..", "..", "config", "crd", "bases", file))
	if err != nil {
		t.Fatal(err)
	}
	crd := &apiextensionsv1.CustomResourceDefinition{}
	if err := yaml.Unmarshal(raw, crd); err != nil {
		t.Fatal(err)
	}
	shipped := crd.DeepCopy()
	older(crd.Spec.Versions[0].Schema.OpenAPIV3Schema)
	if _, err := envtest.InstallCRDs(cfg, envtest.CRDInstallOptions{CRDs: []*apiextensionsv1.CustomResourceDefinition{crd}}); err != nil {
		t.Fatal(err)
	}
	return c, func(rejected func(name string) client.Object) {
		t.Helper()
		if err := c.Get(t.Context(), client.ObjectKeyFromObject(crd), crd); err != nil {
			t.Fatal(err)
		}
		crd.Spec = shipped.Spec
		if err := c.Update(t.Context(), crd); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(30 * time.Second)
		for i := 0; ; i++ {
			err := c.Create(t.Context(), rejected(fmt.Sprintf("new-%d", i)))
			if apierrors.IsInvalid(err) {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("a new object with the removed value: %v", err)
			}
			time.Sleep(200 * time.Millisecond)
		}
	}
}

// A Switch that is still set to push is not configured, and stops nothing else.
var _ = Describe("A Switch that is still set to push", func() {
	BeforeEach(ensureSwitchConfigNamespace)
	It("gets no generation, keeps what it has, and its objects say why", func() {
		const name, other = "push-removed-leaf", "push-removed-other"
		vrf := func(sw, vrfName string) *api.SwitchVRF {
			GinkgoHelper()
			v := &api.SwitchVRF{ObjectMeta: metav1.ObjectMeta{Name: sw + "-" + strings.ToLower(vrfName)}, Spec: api.SwitchVRFSpec{
				NetworkResourceSpec: api.NetworkResourceSpec{SwitchRef: api.NetworkSwitchReference{Name: sw}, ManagementPolicy: api.NetworkManagementPolicyManage}, Name: vrfName}}
			Expect(k8sClient.Create(ctx, v)).To(Succeed())
			return v
		}
		compile := func(sw string) *api.SwitchConfig {
			GinkgoHelper()
			_, err := (&SwitchConfigReconciler{Client: k8sClient, APIReader: k8sClient}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: sw}})
			Expect(err).NotTo(HaveOccurred())
			sc := &api.SwitchConfig{}
			Expect(client.IgnoreNotFound(k8sClient.Get(ctx, client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: sw}, sc))).To(Succeed())
			return sc
		}
		for _, sw := range []string{name, other} {
			Expect(k8sClient.Create(ctx, &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: sw}})).To(Succeed())
			vrf(sw, "VrfA")
		}
		before := compile(name)
		Expect(before.Spec.VRFs).To(HaveLen(1))
		managedByPush(name)
		added := vrf(name, "VrfB")
		after := compile(name)
		Expect(after.Generation).To(Equal(before.Generation))
		Expect(after.UID).To(Equal(before.UID))
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(added), added)).To(Succeed())
		for _, t := range []string{ConditionCompiled, "Ready"} {
			Expect(meta.FindStatusCondition(added.Status.Conditions, t)).To(HaveValue(And(HaveField("Status", metav1.ConditionFalse),
				HaveField("Reason", reasonPushRemoved), HaveField("Message", ContainSubstring("docs/usage/switchlet-migration.md")))), t)
		}
		vrf(other, "VrfB")
		Expect(compile(other).Spec.VRFs).To(HaveLen(2))
	})
})

func deliveryReconciler(t *testing.T, s *api.Switch) (client.Client, *SwitchReconciler) {
	t.Helper()
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = api.AddToScheme(scheme)
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(s).WithObjects(s).Build()
	return c, &SwitchReconciler{Client: c, Scheme: scheme, APIReader: c, Now: func() time.Time { return time.Unix(1000, 0) }}
}

// The API server must not fill the field: a default would also apply to the
// Switches stored without it, all of them configured by push.
var _ = Describe("Switch.spec.configDelivery", func() {
	It("has no default in the CRD", func(ctx SpecContext) {
		s := &api.Switch{ObjectMeta: metav1.ObjectMeta{GenerateName: "no-delivery-"}, Spec: api.SwitchSpec{MacAddress: "02:00:00:00:00:01"}}
		Expect(k8sClient.Create(ctx, s)).To(Succeed())
		DeferCleanup(func(ctx SpecContext) { Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, s))).To(Succeed()) })
		raw := &unstructured.Unstructured{}
		raw.SetGroupVersionKind(api.GroupVersion.WithKind("Switch"))
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(s), raw)).To(Succeed())
		_, found, err := unstructured.NestedFieldNoCopy(raw.Object, "spec", "configDelivery")
		Expect(err).NotTo(HaveOccurred())
		Expect(found).To(BeFalse())
	})
})
