// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

var _ = Describe("SwitchConfig with a Secret that cannot be read", func() {
	BeforeEach(ensureSwitchConfigNamespace)

	secrets := schema.GroupResource{Resource: "secrets"}
	reconcileSwitch := func(r *SwitchConfigReconciler, name string) (ctrl.Result, error) {
		return r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: name}})
	}
	// failing returns a reconciler whose reads of the Secrets in the
	// namespace default end with err.
	failing := func(err error) *SwitchConfigReconciler {
		reader := interceptor.NewClient(watchClient(), interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*corev1.Secret); ok && key.Namespace == "default" {
				return err
			}
			return c.Get(ctx, key, obj, opts...)
		}})
		return &SwitchConfigReconciler{Client: k8sClient, APIReader: reader}
	}
	reconciler := func() *SwitchConfigReconciler {
		return &SwitchConfigReconciler{Client: k8sClient, APIReader: k8sClient}
	}
	switchConfig := func(name string) *api.SwitchConfig {
		GinkgoHelper()
		sc := &api.SwitchConfig{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: name}, sc)).To(Succeed())
		return sc
	}
	condition := func(obj client.Object, conditionType string) metav1.Condition {
		GinkgoHelper()
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), obj)).To(Succeed())
		c := meta.FindStatusCondition(*compileSourceConditions(obj), conditionType)
		Expect(c).NotTo(BeNil())
		return *c
	}
	manage := func(name string) api.NetworkResourceSpec {
		return api.NetworkResourceSpec{SwitchRef: api.NetworkSwitchReference{Name: name}, ManagementPolicy: api.NetworkManagementPolicyManage}
	}
	setup := func(name string) (*api.Switch, *api.SwitchSystem, *corev1.Secret) {
		GinkgoHelper()
		sw := &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: name}}
		secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name + "-snmp", Namespace: "default"}, Data: map[string][]byte{"community": []byte("marker-1")}}
		system := &api.SwitchSystem{ObjectMeta: metav1.ObjectMeta{Name: name + "-system"}, Spec: api.SwitchSystemSpec{
			NetworkResourceSpec: manage(name),
			NTP:                 &api.SystemNTP{Servers: []string{"192.0.2.7"}},
			SNMP:                &api.SystemSNMP{Location: "rack 1", CommunitySecretRef: &api.HostSecretKeyReference{Namespace: "default", Name: secret.Name, Key: "community"}},
		}}
		for _, obj := range []client.Object{sw, secret, system} {
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
		}
		return sw, system, secret
	}
	addVRF := func(name string) *api.SwitchVRF {
		GinkgoHelper()
		vrf := &api.SwitchVRF{ObjectMeta: metav1.ObjectMeta{Name: name + "-vrf"}, Spec: api.SwitchVRFSpec{NetworkResourceSpec: manage(name), Name: "VrfA"}}
		Expect(k8sClient.Create(ctx, vrf)).To(Succeed())
		return vrf
	}

	DescribeTable("keeps the SwitchConfig, says why and compiles again once the Secret can be read",
		func(name string, readErr error, why string) {
			sw, system, _ := setup(name)
			_, err := reconcileSwitch(reconciler(), name)
			Expect(err).NotTo(HaveOccurred())
			before := switchConfig(name)
			Expect(before.Spec.System.NTP.Servers).To(ConsistOf("192.0.2.7"))

			By("changing the network while the Secret cannot be read")
			vrf := addVRF(name)
			broken := failing(readErr)
			_, err = reconcileSwitch(broken, name)
			after := switchConfig(name)
			Expect(after.Spec).To(Equal(before.Spec), "the host settings stay in the SwitchConfig")
			Expect(after.Generation).To(Equal(before.Generation))
			Expect(err).To(HaveOccurred(), "the controller retries an error with backoff")
			Expect(err.Error()).NotTo(ContainSubstring("marker"))

			By("naming the Secret and the cause on the Switch and on its objects")
			for _, obj := range []client.Object{sw, system, vrf} {
				c := condition(obj, ConditionCompiled)
				Expect(c.Status).To(Equal(metav1.ConditionFalse))
				Expect(c.Reason).To(Equal("SecretReadFailed"))
				Expect(c.Message).To(ContainSubstring("default/" + name + "-snmp"))
				Expect(c.Message).To(ContainSubstring(why))
			}
			Expect(condition(system, conditionReady)).To(And(HaveField("Status", metav1.ConditionFalse),
				HaveField("Message", Not(ContainSubstring("Not part of the switch's SwitchConfig")))))
			Expect(condition(system, ConditionApplied)).To(HaveField("Reason", appliedReasonPending), "the switch still has the settings")
			data, err := json.Marshal([]any{sw, system, vrf})
			Expect(err).NotTo(HaveOccurred())
			Expect(string(data)).NotTo(ContainSubstring("marker"))

			By("writing nothing when a retry fails the same way")
			_, err = reconcileSwitch(broken, name)
			Expect(err).To(HaveOccurred())
			for _, obj := range []client.Object{sw, system, vrf} {
				version := obj.GetResourceVersion()
				condition(obj, ConditionCompiled)
				Expect(obj.GetResourceVersion()).To(Equal(version))
			}

			By("reading the Secret again")
			_, err = reconcileSwitch(reconciler(), name)
			Expect(err).NotTo(HaveOccurred())
			recovered := switchConfig(name)
			Expect(recovered.Generation).To(Equal(before.Generation + 1))
			Expect(recovered.Spec.System).To(Equal(before.Spec.System))
			Expect(recovered.Spec.VRFs).To(HaveLen(1))
			for _, obj := range []client.Object{sw, system, vrf} {
				Expect(condition(obj, ConditionCompiled)).To(HaveField("Status", metav1.ConditionTrue))
			}
		},
		Entry("timeout of the request", "secret-read-deadline", context.DeadlineExceeded, "timed out"),
		Entry("timeout reported by kube-apiserver", "secret-read-timeout", apierrors.NewTimeoutError("marker", 1), "timed out"),
		Entry("missing permission", "secret-read-forbidden", apierrors.NewForbidden(secrets, "x", errors.New("marker")), "may not get"),
		Entry("rejected credentials", "secret-read-unauthorized", apierrors.NewUnauthorized("marker"), "credentials"),
		Entry("failing kube-apiserver", "secret-read-internal", apierrors.NewInternalError(errors.New("marker")), "InternalError"),
		Entry("any other error", "secret-read-other", errors.New("marker"), "could not be reached"),
	)

	It("writes no first SwitchConfig without the settings", func() {
		const name = "secret-read-first"
		sw, _, _ := setup(name)
		_, err := reconcileSwitch(failing(context.DeadlineExceeded), name)
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: name}, &api.SwitchConfig{}))).To(BeTrue())
		Expect(err).To(HaveOccurred())
		Expect(condition(sw, ConditionCompiled)).To(HaveField("Reason", "SecretReadFailed"))
	})

	It("still leaves the settings out when the Secret does not exist", func() {
		const name = "secret-read-missing"
		sw, system, secret := setup(name)
		_, err := reconcileSwitch(reconciler(), name)
		Expect(err).NotTo(HaveOccurred())
		before := switchConfig(name)

		Expect(k8sClient.Delete(ctx, secret)).To(Succeed())
		result, err := reconcileSwitch(reconciler(), name)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(switchConfigSecretResync))
		after := switchConfig(name)
		Expect(after.Generation).To(Equal(before.Generation + 1))
		Expect(after.Spec.System).To(BeNil())
		Expect(condition(sw, ConditionCompiled)).To(HaveField("Status", metav1.ConditionTrue))
		Expect(condition(system, ConditionCompiled)).To(HaveField("Reason", compiledReasonSecretUnavailable))
	})
})

func TestSwitchConfigRetryBackoff(t *testing.T) {
	limiter, req := switchConfigRateLimiter(), ctrl.Request{NamespacedName: client.ObjectKey{Name: "leaf1"}}
	last := limiter.When(req)
	for range 30 {
		next := limiter.When(req)
		if next < last || next > switchConfigSecretResync {
			t.Fatalf("backoff went from %s to %s", last, next)
		}
		last = next
	}
	if last != switchConfigSecretResync {
		t.Fatalf("backoff ends at %s, want %s", last, switchConfigSecretResync)
	}
}
