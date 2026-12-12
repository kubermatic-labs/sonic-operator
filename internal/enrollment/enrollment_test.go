// SPDX-License-Identifier: Apache-2.0

package enrollment

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/pem"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	certificatesv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/yaml"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

func csrPEM(t *testing.T, key crypto.Signer, tmpl *x509.CertificateRequest) string {
	t.Helper()
	der, err := x509.CreateCertificateRequest(rand.Reader, tmpl, key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der}))
}

// leaf1Identity is the identity of the fixture's switch leaf-1 (UID
// uid-leaf-1) at provisioning generation 3.
var leaf1Identity = api.SwitchIdentityUsername("leaf-1", "uid-leaf-1", 3)

func TestSwitchIdentityIsUniquePerObject(t *testing.T) {
	a := api.SwitchIdentityUsername("leaf-1", "6f1c1f0e-0000-4000-8000-000000000001", 1)
	b := api.SwitchIdentityUsername("leaf-1", "6f1c1f0e-0000-4000-8000-000000000002", 1)
	if a == b {
		t.Fatalf("two Switch objects named leaf-1 share the identity %s", a)
	}
	if !strings.HasPrefix(a, "switch:leaf-1:") || !strings.HasSuffix(a, ":1") || len(a) != len("switch:leaf-1::1")+api.SwitchIdentityTagLength {
		t.Fatalf("unexpected identity format %q", a)
	}
}

func TestParseSwitchCSR(t *testing.T) {
	p256, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	p224, _ := ecdsa.GenerateKey(elliptic.P224(), rand.Reader)
	_, ed, _ := ed25519.GenerateKey(rand.Reader)
	rsa1024, _ := rsa.GenerateKey(rand.Reader, 1024)
	subject := pkix.Name{CommonName: leaf1Identity, Organization: []string{api.SwitchIdentityGroup}}
	good := csrPEM(t, p256, &x509.CertificateRequest{Subject: subject})

	for _, tc := range []struct {
		name  string
		pem   string
		valid bool
	}{
		{"p256", good, true},
		{"ed25519", csrPEM(t, ed, &x509.CertificateRequest{Subject: subject}), true},
		{"other switch", csrPEM(t, p256, &x509.CertificateRequest{Subject: pkix.Name{CommonName: api.SwitchIdentityUsername("leaf-2", "uid-leaf-1", 3), Organization: []string{api.SwitchIdentityGroup}}}), false},
		{"other generation", csrPEM(t, p256, &x509.CertificateRequest{Subject: pkix.Name{CommonName: api.SwitchIdentityUsername("leaf-1", "uid-leaf-1", 2), Organization: []string{api.SwitchIdentityGroup}}}), false},
		{"earlier Switch object", csrPEM(t, p256, &x509.CertificateRequest{Subject: pkix.Name{CommonName: api.SwitchIdentityUsername("leaf-1", "uid-of-a-deleted-leaf-1", 3), Organization: []string{api.SwitchIdentityGroup}}}), false},
		{"no object tag", csrPEM(t, p256, &x509.CertificateRequest{Subject: pkix.Name{CommonName: "switch:leaf-1:3", Organization: []string{api.SwitchIdentityGroup}}}), false},
		{"masters", csrPEM(t, p256, &x509.CertificateRequest{Subject: pkix.Name{CommonName: leaf1Identity, Organization: []string{"system:masters"}}}), false},
		{"extra group", csrPEM(t, p256, &x509.CertificateRequest{Subject: pkix.Name{CommonName: leaf1Identity, Organization: []string{api.SwitchIdentityGroup, "system:masters"}}}), false},
		{"extra subject field", csrPEM(t, p256, &x509.CertificateRequest{Subject: pkix.Name{CommonName: leaf1Identity, Organization: []string{api.SwitchIdentityGroup}, OrganizationalUnit: []string{"x"}}}), false},
		{"dns san", csrPEM(t, p256, &x509.CertificateRequest{Subject: subject, DNSNames: []string{"kubernetes"}}), false},
		{"ip san", csrPEM(t, p256, &x509.CertificateRequest{Subject: subject, IPAddresses: []net.IP{net.ParseIP("10.0.0.1")}}), false},
		{"extension", csrPEM(t, p256, &x509.CertificateRequest{Subject: subject, ExtraExtensions: []pkix.Extension{{Id: asn1.ObjectIdentifier{1, 2, 3, 4}, Value: []byte{5, 0}}}}), false},
		{"p224", csrPEM(t, p224, &x509.CertificateRequest{Subject: subject}), false},
		{"rsa1024", csrPEM(t, rsa1024, &x509.CertificateRequest{Subject: subject}), false},
		{"not pem", "garbage", false},
		{"trailing data", good + "trailing", false},
		{"wrong block", strings.Replace(good, "CERTIFICATE REQUEST", "CERTIFICATE", 2), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseSwitchCSR(tc.pem, leaf1Identity)
			if tc.valid && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !tc.valid && err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}

func TestTokenHashing(t *testing.T) {
	token, hash, err := newToken()
	if err != nil {
		t.Fatal(err)
	}
	if len(token) < 40 || strings.Contains(hash, token) {
		t.Fatalf("token %q too short or contained in its hash", token)
	}
	if !tokenMatches(token, hash) || tokenMatches(token+"x", hash) || tokenMatches(token, "zz") {
		t.Fatal("token comparison is wrong")
	}
	other, _, _ := newToken()
	if other == token {
		t.Fatal("tokens repeat")
	}
}

// fixture builds a Server on a fake client with one enrolling switch whose
// window is open.
type fixture struct {
	c      client.Client
	server *Server
	sw     *api.Switch
	now    time.Time
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{api.AddToScheme, corev1.AddToScheme, certificatesv1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	sw := &api.Switch{
		ObjectMeta: metav1.ObjectMeta{Name: "leaf-1", UID: "uid-leaf-1"},
		Spec:       api.SwitchSpec{MacAddress: "AA:BB:CC:DD:EE:01", SerialNumber: "SN1", ProvisioningGeneration: 3},
		Status: api.SwitchStatus{Enrollment: &api.SwitchEnrollmentStatus{
			ProvisioningGeneration: 3,
			WindowOpenedAt:         &metav1.Time{Time: now},
			WindowExpiresAt:        &metav1.Time{Time: now.Add(DefaultWindow)},
		}},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(sw).WithStatusSubresource(&api.Switch{}).Build()
	f := &fixture{c: c, sw: sw, now: now}
	f.server = NewServer(c, c, Options{Now: func() time.Time { return f.now }})
	return f
}

func (f *fixture) request(t *testing.T, token string) *EnrollRequest {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	return &EnrollRequest{
		Switch: "leaf-1", Token: token, SerialNumber: "SN1", MACAddress: "aa:bb:cc:dd:ee:01",
		CertificateSigningRequest: csrPEM(t, key, &x509.CertificateRequest{Subject: pkix.Name{CommonName: leaf1Identity, Organization: []string{api.SwitchIdentityGroup}}}),
	}
}

func status(err error) int {
	var e *Error
	if errors.As(err, &e) {
		return e.Status
	}
	return 0
}

func TestConcurrentRedemptionsSucceedOnce(t *testing.T) {
	f := newFixture(t)
	token, err := f.server.IssueToken(context.Background(), f.sw)
	if err != nil {
		t.Fatal(err)
	}
	before := testutil.ToFloat64(enrollmentConflicts.WithLabelValues("leaf-1"))

	const n = 8
	var wg sync.WaitGroup
	codes := make([]int, n)
	for i := range n {
		req := f.request(t, token)
		wg.Go(func() {
			_, code, err := f.server.Redeem(context.Background(), req)
			if err != nil {
				code = status(err)
			}
			codes[i] = code
		})
	}
	wg.Wait()
	created, conflicts := 0, 0
	for _, c := range codes {
		switch c {
		case http.StatusCreated:
			created++
		case http.StatusConflict:
			conflicts++
		default:
			t.Errorf("unexpected status %d", c)
		}
	}
	if created != 1 || conflicts != n-1 {
		t.Fatalf("created=%d conflicts=%d, want 1 and %d", created, conflicts, n-1)
	}
	csrs := &certificatesv1.CertificateSigningRequestList{}
	if err := f.c.List(context.Background(), csrs); err != nil {
		t.Fatal(err)
	}
	if len(csrs.Items) != 1 {
		t.Fatalf("%d CertificateSigningRequests, want 1", len(csrs.Items))
	}
	if got := testutil.ToFloat64(enrollmentConflicts.WithLabelValues("leaf-1")) - before; got != n-1 {
		t.Errorf("conflict metric rose by %v, want %d", got, n-1)
	}
	sw := &api.Switch{}
	if err := f.c.Get(context.Background(), client.ObjectKey{Name: "leaf-1"}, sw); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, c := range sw.Status.Conditions {
		found = found || (c.Type == api.SwitchConditionEnrollmentConflict && c.Status == metav1.ConditionTrue)
	}
	if !found {
		t.Error("EnrollmentConflict is not set on the Switch")
	}
}

func (f *fixture) conflictSet(t *testing.T) bool {
	t.Helper()
	sw := &api.Switch{}
	if err := f.c.Get(context.Background(), client.ObjectKey{Name: "leaf-1"}, sw); err != nil {
		t.Fatal(err)
	}
	for _, c := range sw.Status.Conditions {
		if c.Type == api.SwitchConditionEnrollmentConflict && c.Status == metav1.ConditionTrue {
			return true
		}
	}
	return false
}

func conflictCount() float64 {
	return testutil.ToFloat64(enrollmentConflicts.WithLabelValues("leaf-1"))
}

func (f *fixture) issue(t *testing.T) string {
	t.Helper()
	token, err := f.server.IssueToken(context.Background(), f.sw)
	if err != nil {
		t.Fatal(err)
	}
	return token
}

// A ZTP retry before redemption replaces the token; redeeming the latest
// token is the normal case and raises no alarm.
func TestReissueBeforeRedemptionIsNoConflict(t *testing.T) {
	f := newFixture(t)
	before := conflictCount()
	f.issue(t)
	f.issue(t)
	latest := f.issue(t)
	if _, code, err := f.server.Redeem(context.Background(), f.request(t, latest)); err != nil || code != http.StatusCreated {
		t.Fatalf("redeeming the latest token: %d %v", code, err)
	}
	if got := conflictCount() - before; got != 0 {
		t.Errorf("conflict metric rose by %v on a plain retry", got)
	}
	if f.conflictSet(t) {
		t.Error("EnrollmentConflict set on a plain retry")
	}
}

// Order 1: the switch fetches T1, an attacker fetches T2 (T1 superseded) and
// redeems it first; the switch then presents T1.
func TestSupersededTokenAfterRedemptionIsConflict(t *testing.T) {
	f := newFixture(t)
	before := conflictCount()
	t1 := f.issue(t)
	t2 := f.issue(t)
	if _, code, err := f.server.Redeem(context.Background(), f.request(t, t2)); err != nil || code != http.StatusCreated {
		t.Fatalf("attacker redeem: %d %v", code, err)
	}
	if _, _, err := f.server.Redeem(context.Background(), f.request(t, t1)); status(err) != http.StatusConflict {
		t.Fatalf("superseded token after redemption: %v", err)
	}
	if got := conflictCount() - before; got != 1 {
		t.Errorf("conflict metric rose by %v, want 1", got)
	}
	if !f.conflictSet(t) {
		t.Error("EnrollmentConflict is not set")
	}
}

// Order 1b: the superseded token is presented before the current one is
// redeemed. That is reported, and the current token is then refused too.
func TestSupersededTokenBeforeRedemptionBlocksTheWindow(t *testing.T) {
	f := newFixture(t)
	before := conflictCount()
	t1 := f.issue(t)
	t2 := f.issue(t)
	if _, _, err := f.server.Redeem(context.Background(), f.request(t, t1)); status(err) != http.StatusConflict {
		t.Fatalf("superseded token: %v", err)
	}
	if _, _, err := f.server.Redeem(context.Background(), f.request(t, t2)); status(err) != http.StatusConflict {
		t.Fatalf("current token after a superseded one was presented: %v", err)
	}
	// A reissue keeps the window blocked.
	t3 := f.issue(t)
	if _, _, err := f.server.Redeem(context.Background(), f.request(t, t3)); status(err) != http.StatusConflict {
		t.Fatalf("reissued token after a superseded one was presented: %v", err)
	}
	if got := conflictCount() - before; got != 3 {
		t.Errorf("conflict metric rose by %v, want 3", got)
	}
	if !f.conflictSet(t) {
		t.Error("EnrollmentConflict is not set")
	}
	csrs := &certificatesv1.CertificateSigningRequestList{}
	if err := f.c.List(context.Background(), csrs); err != nil || len(csrs.Items) != 0 {
		t.Fatalf("%d CertificateSigningRequests created, want 0 (%v)", len(csrs.Items), err)
	}
}

// Order 2: the attacker fetches and redeems first; the switch's ZTP request
// is then refused and reported.
func TestIssueAfterRedemptionIsConflict(t *testing.T) {
	f := newFixture(t)
	before := conflictCount()
	t1 := f.issue(t)
	if _, code, err := f.server.Redeem(context.Background(), f.request(t, t1)); err != nil || code != http.StatusCreated {
		t.Fatalf("redeem: %d %v", code, err)
	}
	if _, err := f.server.IssueToken(context.Background(), f.sw); status(err) != http.StatusConflict {
		t.Fatalf("issue after redemption: %v", err)
	}
	if got := conflictCount() - before; got != 1 {
		t.Errorf("conflict metric rose by %v, want 1", got)
	}
	if !f.conflictSet(t) {
		t.Error("EnrollmentConflict is not set")
	}
}

// An unknown token still gets the uniform refusal and no conflict.
func TestUnknownTokenIsNoConflict(t *testing.T) {
	f := newFixture(t)
	before := conflictCount()
	f.issue(t)
	_, _, err := f.server.Redeem(context.Background(), f.request(t, "not-a-token"))
	if status(err) != http.StatusForbidden || err.Error() != "enrollment refused" {
		t.Fatalf("unknown token: %v", err)
	}
	if conflictCount() != before || f.conflictSet(t) {
		t.Error("an unknown token was reported as a conflict")
	}
}

func TestReissueIsBounded(t *testing.T) {
	f := newFixture(t)
	for range maxSupersededTokens + 1 {
		f.issue(t)
	}
	if _, err := f.server.IssueToken(context.Background(), f.sw); status(err) != http.StatusForbidden {
		t.Fatalf("issue beyond the reissue bound: %v", err)
	}
}

// The provisioning server holds get on CSRs, not list or watch, so it must
// read them through the uncached reader: a cached read through the client
// would wait for an informer that never syncs.
func TestCSRReadsBypassTheCache(t *testing.T) {
	f := newFixture(t)
	cached := interceptor.NewClient(f.c.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*certificatesv1.CertificateSigningRequest); ok {
				return errors.New("cached CSR read: informer never syncs without list and watch")
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
	f.server = NewServer(cached, f.c, Options{Now: func() time.Time { return f.now }})
	req := f.request(t, f.issue(t))
	if _, code, err := f.server.Redeem(context.Background(), req); err != nil || code != http.StatusCreated {
		t.Fatalf("redeem: %d %v", code, err)
	}
	// The identical retry reads the existing request.
	if _, code, err := f.server.Redeem(context.Background(), req); err != nil || code != http.StatusOK {
		t.Fatalf("retry: %d %v", code, err)
	}
}

func TestIssueAndRedeemRespectTheWindow(t *testing.T) {
	f := newFixture(t)
	token, err := f.server.IssueToken(context.Background(), f.sw)
	if err != nil {
		t.Fatal(err)
	}
	f.now = f.now.Add(DefaultWindow)
	if _, _, err := f.server.Redeem(context.Background(), f.request(t, token)); status(err) != http.StatusForbidden {
		t.Fatalf("redeem after the window: %v", err)
	}
	if _, err := f.server.IssueToken(context.Background(), f.sw); status(err) != http.StatusForbidden {
		t.Fatalf("issue after the window: %v", err)
	}
	f.sw.Spec.ProvisioningGeneration = 4
	if _, err := f.server.IssueToken(context.Background(), f.sw); status(err) != http.StatusForbidden {
		t.Fatalf("issue for a generation without a window: %v", err)
	}
}

func TestNeverTakesOverAForeignSecret(t *testing.T) {
	f := newFixture(t)
	foreign := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: DefaultNamespace, Name: "leaf-1"}, Data: map[string][]byte{"x": []byte("y")}}
	if err := f.c.Create(context.Background(), foreign); err != nil {
		t.Fatal(err)
	}
	if _, err := f.server.IssueToken(context.Background(), f.sw); err == nil {
		t.Fatal("issued a token over a foreign Secret")
	}
	got := &corev1.Secret{}
	if err := f.c.Get(context.Background(), client.ObjectKeyFromObject(foreign), got); err != nil || string(got.Data["x"]) != "y" {
		t.Fatalf("foreign Secret changed: %v %v", got.Data, err)
	}
}

func TestSwitchletArtifactValidation(t *testing.T) {
	if err := (&SwitchletArtifact{Digest: "sha256:" + strings.Repeat("0", 64)}).Validate(); err != nil {
		t.Fatal(err)
	}
	for _, a := range []SwitchletArtifact{{Digest: "sha256:abc"}, {Digest: "md5:" + strings.Repeat("0", 32)}, {Digest: "sha256:" + strings.Repeat("0", 64), SigningKey: "nope"}} {
		if err := a.Validate(); err == nil {
			t.Errorf("accepted %+v", a)
		}
	}
	if err := ValidateAPIServer("http://api:6443", nil); err == nil {
		t.Error("accepted a plain-HTTP API server")
	}
}

// TestManagerCannotApproveCertificates guards that the identity the
// provisioning server runs as can create CertificateSigningRequests but
// cannot approve or sign them. If a later change gives the manager an
// approver, the approver must run under a separate identity, or this test
// must move to the provisioning server's own role.
func TestManagerCannotApproveCertificates(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "config", "rbac", "role.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	role := &rbacv1.ClusterRole{}
	if err := yaml.Unmarshal(data, role); err != nil {
		t.Fatal(err)
	}
	canCreate := false
	for _, rule := range role.Rules {
		for _, group := range rule.APIGroups {
			if group != "certificates.k8s.io" && group != "*" {
				continue
			}
			for _, res := range rule.Resources {
				switch {
				case res == "certificatesigningrequests/approval", res == "certificatesigningrequests/status", res == "signers", res == "*", strings.HasSuffix(res, "/*"):
					t.Errorf("manager role grants %v on %s", rule.Verbs, res)
				case res == "certificatesigningrequests":
					for _, v := range rule.Verbs {
						switch v {
						case "create":
							canCreate = true
						case "get":
						default:
							t.Errorf("manager role grants %s on certificatesigningrequests", v)
						}
					}
				}
			}
		}
	}
	if !canCreate {
		t.Error("manager role cannot create certificatesigningrequests")
	}
}
