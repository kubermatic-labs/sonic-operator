// SPDX-License-Identifier: Apache-2.0

package kubectlsonic

import (
	"bytes"
	"context"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	certificatesv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	kubefake "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
)

func wantFinding(t *testing.T, f finding, state requirementState, found string) {
	t.Helper()
	if f.state != state || !strings.Contains(f.found, found) {
		t.Fatalf("got %s %q, want %s with %q", f.state, f.found, state, found)
	}
	if f.state != requirementMet && f.do == "" {
		t.Fatalf("%s without saying what to do: %q", f.state, f.found)
	}
}

func forbidList(c *kubefake.Clientset, resource string) {
	c.PrependReactor("list", resource, func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: resource}, "", errors.New("test"))
	})
}

func apiServerPod(name string, command ...string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: metav1.NamespaceSystem, Labels: map[string]string{"component": "kube-apiserver"}},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "kube-apiserver", Image: "x", Command: command}}},
	}
}

func TestPreflightSubjectRestriction(t *testing.T) {
	good := apiServerPod("api-a", "kube-apiserver", "--disable-admission-plugins=ServiceAccount", "--v=2")
	for name, tc := range map[string]struct {
		pods  []runtime.Object
		state requirementState
		found string
	}{
		"not listed":          {[]runtime.Object{good}, requirementMet, "api-a"},
		"no flag":             {[]runtime.Object{apiServerPod("api-a", "/usr/bin/kube-apiserver")}, requirementMet, "api-a"},
		"listed in one":       {[]runtime.Object{good, apiServerPod("api-b", "kube-apiserver", "--disable-admission-plugins=A,CertificateSubjectRestriction")}, requirementNotMet, "api-b"},
		"separate value":      {[]runtime.Object{apiServerPod("api-b", "kube-apiserver", "--disable_admission_plugins", "CertificateSubjectRestriction")}, requirementNotMet, "api-b"},
		"no pods":             {nil, requirementNotChecked, "not visible"},
		"started by a script": {[]runtime.Object{good, apiServerPod("api-b", "sh", "-c", "exec kube-apiserver $FLAGS")}, requirementNotChecked, "api-b"},
		"variable":            {[]runtime.Object{apiServerPod("api-b", "kube-apiserver", "--disable-admission-plugins=$(OFF)")}, requirementNotChecked, "api-b"},
	} {
		t.Run(name, func(t *testing.T) {
			p := newPreflight(kubefake.NewClientset(tc.pods...), preflightFlags{}, io.Discard, time.Millisecond)
			wantFinding(t, p.checkSubjectRestriction(t.Context()), tc.state, tc.found)
		})
	}
	c := kubefake.NewClientset(good)
	forbidList(c, "pods")
	wantFinding(t, newPreflight(c, preflightFlags{}, io.Discard, time.Millisecond).checkSubjectRestriction(t.Context()), requirementNotChecked, "no permission")
}

func TestPreflightBindings(t *testing.T) {
	authenticated := []rbacv1.Subject{{Kind: rbacv1.GroupKind, APIGroup: rbacv1.GroupName, Name: "system:authenticated"}}
	defaults := &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "system:discovery"}, Subjects: authenticated,
		RoleRef: rbacv1.RoleRef{Kind: "ClusterRole", Name: "system:discovery"}}
	cluster := &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "addon"}, Subjects: authenticated,
		RoleRef: rbacv1.RoleRef{Kind: "ClusterRole", Name: "view"}}
	// A Role may carry the name of a default ClusterRole.
	namespaced := &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "addon", Namespace: "apps"}, Subjects: authenticated,
		RoleRef: rbacv1.RoleRef{Kind: "Role", Name: "system:discovery"}}
	other := &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "admins"},
		Subjects: []rbacv1.Subject{{Kind: rbacv1.GroupKind, Name: "system:masters"}}, RoleRef: rbacv1.RoleRef{Kind: "ClusterRole", Name: "cluster-admin"}}
	check := func(c *kubefake.Clientset) finding {
		return newPreflight(c, preflightFlags{}, io.Discard, time.Millisecond).checkBindings(t.Context())
	}
	wantFinding(t, check(kubefake.NewClientset(defaults, other)), requirementMet, "")
	f := check(kubefake.NewClientset(defaults, other, cluster, namespaced))
	wantFinding(t, f, requirementNotMet, "ClusterRoleBinding addon -> ClusterRole view")
	wantFinding(t, f, requirementNotMet, "RoleBinding apps/addon -> Role system:discovery")

	// Half of the picture is never a pass, but what it shows counts.
	c := kubefake.NewClientset(defaults)
	forbidList(c, "rolebindings")
	wantFinding(t, check(c), requirementNotChecked, "no permission")
	c = kubefake.NewClientset(defaults)
	forbidList(c, "clusterrolebindings")
	wantFinding(t, check(c), requirementNotChecked, "no permission")
	c = kubefake.NewClientset(cluster)
	forbidList(c, "rolebindings")
	wantFinding(t, check(c), requirementNotMet, "incomplete")
}

func TestPreflightSeats(t *testing.T) {
	const line = "# TYPE x gauge\n" + `apiserver_flowcontrol_nominal_limit_seats{priority_level="system"} 900` + "\n" +
		`apiserver_flowcontrol_nominal_limit_seats{priority_level="sonic-operator-switches"} 24` + "\n"
	for name, tc := range map[string]struct {
		switches int
		metrics  string
		err      error
		state    requirementState
		found    string
	}{
		"fits":          {500, line, nil, requirementMet, "less than 240 ms"},
		"limit":         {600, line, nil, requirementMet, "24 seats"},
		"does not fit":  {601, line, nil, requirementNotMet, "24 seats"},
		"no level":      {5, "x 1\n", nil, requirementNotChecked, "no seats"},
		"no number":     {0, line, nil, requirementNotChecked, "number of switches"},
		"no permission": {5, "", apierrors.NewForbidden(schema.GroupResource{}, "", errors.New("test")), requirementNotChecked, "no permission"},
	} {
		t.Run(name, func(t *testing.T) {
			p := newPreflight(kubefake.NewClientset(), preflightFlags{switches: tc.switches}, io.Discard, time.Millisecond)
			p.metrics = func(context.Context) (io.ReadCloser, error) {
				return io.NopCloser(strings.NewReader(tc.metrics)), tc.err
			}
			wantFinding(t, p.checkSeats(t.Context()), tc.state, tc.found)
		})
	}
}

func TestPreflightAPIAddress(t *testing.T) {
	// The certificate of httptest is for example.com and signs itself.
	srv := httptest.NewUnstartedServer(http.NotFoundHandler())
	srv.Config.ErrorLog = nil
	srv.StartTLS()
	defer srv.Close()
	ca := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}))
	root := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "kube-root-ca.crt", Namespace: "default"}, Data: map[string]string{"ca.crt": ca}}
	otherCA := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(otherCA, []byte(newSigner(t).caPEM), 0o600); err != nil {
		t.Fatal(err)
	}
	check := func(f preflightFlags, objs ...runtime.Object) finding {
		p := newPreflight(kubefake.NewClientset(objs...), f, io.Discard, time.Millisecond)
		p.dial = func(ctx context.Context, network, address string) (net.Conn, error) {
			if strings.HasPrefix(address, "unreachable") {
				return nil, errors.New("no such host")
			}
			return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
		}
		return p.checkAPIAddress(t.Context())
	}
	wantFinding(t, check(preflightFlags{apiServer: "https://example.com:6443"}, root), requirementMet, "example.com:6443")
	wantFinding(t, check(preflightFlags{apiServer: "https://api.test"}, root), requirementNotMet, "only example.com")
	wantFinding(t, check(preflightFlags{apiServer: "https://example.com", caFile: otherCA}, root), requirementNotMet, "does not verify against the CA")
	// Switches verify an IP address against the certificate like a name, so
	// it works; a DNS name is only recommended.
	for _, u := range []string{"https://127.0.0.1:6443", "https://[::1]:6443"} {
		f := check(preflightFlags{apiServer: u}, root)
		wantFinding(t, f, requirementMet, "is an IP address")
		if !strings.Contains(f.do, "DNS name in the serving certificate is recommended") {
			t.Errorf("%s: no recommendation: %+v", u, f)
		}
	}
	wantFinding(t, check(preflightFlags{apiServer: "https://192.0.2.1:6443"}, root), requirementNotMet, "does not have the name or address 192.0.2.1")
	wantFinding(t, check(preflightFlags{apiServer: "https://127.0.0.1", caFile: otherCA}, root), requirementNotMet, "does not verify against the CA")
	wantFinding(t, check(preflightFlags{apiServer: "http://example.com"}, root), requirementNotMet, "not an https URL")
	wantFinding(t, check(preflightFlags{apiServer: "https://unreachable"}, root), requirementNotChecked, "no such host")
	wantFinding(t, check(preflightFlags{apiServer: "https://example.com"}), requirementNotChecked, "kube-root-ca.crt")
	wantFinding(t, check(preflightFlags{}), requirementNotChecked, "not known")
	for _, u := range []string{"https://user:s3cret@example.com", "https://user:s3cret@example.com:bad"} {
		f := check(preflightFlags{apiServer: u}, root)
		wantFinding(t, f, requirementNotMet, "")
		if strings.Contains(f.found+f.do, "s3cret") {
			t.Fatalf("password printed: %+v", f)
		}
	}
}

// signingPreflight returns a preflight on a fake client that allows
// everything, with short timeouts.
func signingPreflight(c *kubefake.Clientset) *preflight {
	c.PrependReactor("create", "selfsubjectaccessreviews", func(a clienttesting.Action) (bool, runtime.Object, error) {
		review := a.(clienttesting.CreateAction).GetObject().DeepCopyObject()
		allowReview(review)
		return true, review, nil
	})
	p := newPreflight(c, preflightFlags{signTest: true}, io.Discard, time.Millisecond)
	p.signingTimeout, p.cleanupTimeout, p.settle = 50*time.Millisecond, 200*time.Millisecond, 20*time.Millisecond
	return p
}

func csrCount(t *testing.T, c *kubefake.Clientset) int {
	t.Helper()
	l, err := c.CertificatesV1().CertificateSigningRequests().List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return len(l.Items)
}

// The answer to the create is lost, but kube-apiserver carried it out,
// possibly only after the first delete.
func TestPreflightDeletesARequestWhoseCreateFailed(t *testing.T) {
	c := kubefake.NewClientset()
	p := signingPreflight(c)
	p.settle = 500 * time.Millisecond
	p.cleanupTimeout = 5 * time.Second
	created := make(chan struct{})
	c.PrependReactor("create", "certificatesigningrequests", func(a clienttesting.Action) (bool, runtime.Object, error) {
		obj := a.(clienttesting.CreateAction).GetObject()
		time.AfterFunc(20*time.Millisecond, func() { _ = c.Tracker().Add(obj); close(created) })
		return true, nil, errors.New("connection reset")
	})
	f, leftover := p.checkSigning(t.Context())
	wantFinding(t, f, requirementNotChecked, "connection reset")
	<-created
	if leftover != nil {
		t.Fatal(leftover)
	}
	if n := csrCount(t, c); n != 0 {
		t.Fatalf("%d requests left", n)
	}
}

func TestPreflightRetriesTheDeletionAndReportsALeftover(t *testing.T) {
	c := kubefake.NewClientset()
	p := signingPreflight(c)
	failures := 3
	c.PrependReactor("delete", "certificatesigningrequests", func(clienttesting.Action) (bool, runtime.Object, error) {
		failures--
		return failures >= 0, nil, errors.New("unavailable")
	})
	f, leftover := p.checkSigning(t.Context())
	wantFinding(t, f, requirementNotMet, "not signed")
	if leftover != nil || csrCount(t, c) != 0 {
		t.Fatalf("leftover %v, %d requests", leftover, csrCount(t, c))
	}

	failures = 1 << 30
	var out bytes.Buffer
	p.out = &out
	err := p.run(t.Context())
	if err == nil || !strings.Contains(err.Error(), "delete it with: kubectl delete csr "+signingTestPrefix) || !errors.Is(err, ErrRequirementNotMet) {
		t.Fatalf("a request left behind is not reported: %v", err)
	}
	if !strings.Contains(out.String(), "creating and approving CertificateSigningRequest "+signingTestPrefix) {
		t.Fatalf("not announced:\n%s", out.String())
	}
}

func TestPreflightRequestFailedOrDenied(t *testing.T) {
	for condition, want := range map[certificatesv1.RequestConditionType]requirementState{
		certificatesv1.CertificateFailed: requirementNotMet,
		certificatesv1.CertificateDenied: requirementNotChecked,
	} {
		c := kubefake.NewClientset()
		p := signingPreflight(c)
		c.PrependReactor("get", "certificatesigningrequests", func(a clienttesting.Action) (bool, runtime.Object, error) {
			obj, err := c.Tracker().Get(a.GetResource(), "", a.(clienttesting.GetAction).GetName())
			if err != nil {
				return true, nil, err
			}
			csr := obj.(*certificatesv1.CertificateSigningRequest).DeepCopy()
			csr.Status.Conditions = append(csr.Status.Conditions, certificatesv1.CertificateSigningRequestCondition{Type: condition, Reason: "Because"})
			return true, csr, nil
		})
		f, leftover := p.checkSigning(t.Context())
		wantFinding(t, f, want, "Because")
		if leftover != nil || csrCount(t, c) != 0 {
			t.Fatalf("leftover %v, %d requests", leftover, csrCount(t, c))
		}
	}
}
