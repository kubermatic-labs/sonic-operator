// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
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
		Entry("404 of a proxy", "secret-read-proxy", apierrors.NewGenericServerResponse(http.StatusNotFound, "get", secrets, "x", "marker: 404 page not found", 0, true), "HTTP status 404"),
		Entry("any other error", "secret-read-other", errors.New("marker"), "could not be reached"),
	)

	It("goes on reporting what the switch applied", func() {
		const name = "secret-read-applied"
		sw, system, _ := setup(name)
		vrf := addVRF(name)
		_, err := reconcileSwitch(reconciler(), name)
		Expect(err).NotTo(HaveOccurred())
		sc := switchConfig(name)
		Expect(condition(vrf, ConditionApplied)).To(HaveField("Reason", appliedReasonPending))
		Expect(sw.Status.AppliedSwitchConfigGeneration).To(BeZero())

		By("applying the generation while the Secret cannot be read")
		sc.Status.AttemptedGeneration, sc.Status.AppliedGeneration = sc.Generation, sc.Generation
		for _, t := range []string{api.SwitchConfigConditionConfigured, api.SwitchConfigConditionRunning, api.SwitchConfigConditionPersisted} {
			meta.SetStatusCondition(&sc.Status.Conditions, metav1.Condition{Type: t, Status: metav1.ConditionTrue, ObservedGeneration: sc.Generation, Reason: "Test"})
		}
		Expect(k8sClient.Status().Update(ctx, sc)).To(Succeed())
		_, err = reconcileSwitch(failing(context.DeadlineExceeded), name)
		Expect(err).To(HaveOccurred())
		Expect(condition(sw, ConditionCompiled)).To(HaveField("Reason", "SecretReadFailed"))
		Expect(sw.Status.SwitchConfigGeneration).To(Equal(sc.Generation))
		Expect(sw.Status.AppliedSwitchConfigGeneration).To(Equal(sc.Generation))
		Expect(condition(vrf, ConditionApplied)).To(HaveField("Status", metav1.ConditionTrue))
		Expect(condition(system, conditionReady)).To(HaveField("Status", metav1.ConditionFalse), "whether the switch has the current value is not known")
	})

	It("reads a Secret once in one reconcile and gives up a read that hangs", func() {
		const name = "secret-read-once"
		_, system, secret := setup(name)
		system.Spec.SNMP.Users = []api.SystemSNMPUser{{Name: "monitor", SecurityLevel: "authNoPriv", AuthProtocol: "SHA",
			AuthPasswordSecretRef: api.HostSecretKeyReference{Namespace: "default", Name: secret.Name, Key: "auth"}}}
		Expect(k8sClient.Update(ctx, system)).To(Succeed())
		secret.Data["auth"] = []byte("marker-password")
		Expect(k8sClient.Update(ctx, secret)).To(Succeed())
		reads, hang := 0, false
		reader := interceptor.NewClient(watchClient(), interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*corev1.Secret); ok && key.Name == secret.Name {
				reads++
				if hang {
					<-ctx.Done()
					return ctx.Err()
				}
			}
			return c.Get(ctx, key, obj, opts...)
		}})
		r := &SwitchConfigReconciler{Client: k8sClient, APIReader: reader, SecretReadTimeout: 100 * time.Millisecond}
		_, err := reconcileSwitch(r, name)
		Expect(err).NotTo(HaveOccurred())
		Expect(switchConfig(name).Spec.System.SNMP.Users).To(HaveLen(1))
		Expect(reads).To(Equal(1))

		By("hanging")
		reads, hang = 0, true
		_, err = reconcileSwitch(r, name)
		Expect(err).To(MatchError(ContainSubstring("timed out")))
		Expect(reads).To(Equal(1))

		By("reading again in the next reconcile")
		hang = false
		_, err = reconcileSwitch(r, name)
		Expect(err).NotTo(HaveOccurred())
		Expect(reads).To(Equal(2))
	})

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

// The message names the cause of the usual connection errors, taken here from
// real requests, without the text of the error.
func TestSecretReadErrorNamesTheCause(t *testing.T) {
	t.Parallel()
	request := func(url string) error {
		resp, err := (&http.Client{Timeout: 10 * time.Second}).Get(url)
		if err == nil {
			_ = resp.Body.Close()
		}
		return err
	}
	untrusted := httptest.NewTLSServer(http.NotFoundHandler())
	defer untrusted.Close()
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	proxy := httptest.NewServer(http.NotFoundHandler())
	defer proxy.Close()
	_, proxied := kubernetes.NewForConfigOrDie(&rest.Config{Host: proxy.URL}).CoreV1().Secrets("ns").Get(t.Context(), "snmp", metav1.GetOptions{})
	if !apierrors.IsNotFound(proxied) || secretMissing(proxied) {
		t.Errorf("the 404 of a proxy counts as a missing Secret: %v", proxied)
	}
	if !secretMissing(apierrors.NewNotFound(schema.GroupResource{Resource: "secrets"}, "snmp")) {
		t.Error("the 404 of kube-apiserver does not count as a missing Secret")
	}
	unexpected := func(code int) error {
		return apierrors.NewGenericServerResponse(code, "get", schema.GroupResource{Resource: "secrets"}, "x", "marker", 0, true)
	}
	for name, tt := range map[string]struct {
		err  error
		says string
	}{
		"certificate":           {request(untrusted.URL + "/marker"), "TLS certificate"},
		"refused connection":    {request(closed.URL + "/marker"), "refused the connection"},
		"DNS":                   {&net.OpError{Op: "dial", Err: &net.DNSError{Err: "marker", Name: "marker", IsNotFound: true}}, "DNS"},
		"404 of a proxy":        {proxied, "HTTP status 404 is not one of the Kubernetes API"},
		"403 of a proxy":        {unexpected(http.StatusForbidden), "HTTP status 403 is not one of the Kubernetes API"},
		"429 as plain text":     {unexpected(http.StatusTooManyRequests), "TooManyRequests (HTTP status 429)"},
		"504 of a proxy":        {unexpected(http.StatusGatewayTimeout), "timed out"},
		"403 of kube-apiserver": {apierrors.NewForbidden(schema.GroupResource{Resource: "secrets"}, "x", errors.New("marker")), "verb get on Secrets in namespace ns"},
	} {
		if tt.err == nil {
			t.Errorf("%s: no error", name)
			continue
		}
		got := newSecretReadError(api.HostSecretKeyReference{Namespace: "ns", Name: "snmp", Key: "community"}, tt.err).Error()
		if !strings.Contains(got, "Secret ns/snmp") || !strings.Contains(got, tt.says) || strings.Contains(got, "marker") {
			t.Errorf("%s: %q does not say %q, or repeats the error", name, got, tt.says)
		}
	}
	if got := errorTypes(request(closed.URL + "/marker")); !strings.Contains(got, "*url.Error > *net.OpError") || strings.Contains(got, "marker") {
		t.Errorf("error types: %q", got)
	}
}
