// SPDX-License-Identifier: Apache-2.0

package enrollment

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"strings"
	"testing"
	"time"

	certificatesv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

func TestParseSwitchUsername(t *testing.T) {
	for _, tc := range []struct {
		in   string
		name string
		gen  int64
		ok   bool
	}{
		{"switch:leaf-1:3", "leaf-1", 3, true},
		{"switch:leaf-1:0", "", 0, false},
		{"switch:leaf-1:-1", "", 0, false},
		{"switch:leaf-1:03", "", 0, false},
		{"switch:leaf-1", "", 0, false},
		{"switch::1", "", 0, false},
		{"switch:leaf-1:3:wirelet", "", 0, false},
		{"system:node:leaf-1", "", 0, false},
		{"leaf-1:3", "", 0, false},
	} {
		name, gen, ok := ParseSwitchUsername(tc.in)
		if name != tc.name || gen != tc.gen || ok != tc.ok {
			t.Errorf("ParseSwitchUsername(%q) = %q, %d, %v; want %q, %d, %v", tc.in, name, gen, ok, tc.name, tc.gen, tc.ok)
		}
	}
}

func TestClassifyCSR(t *testing.T) {
	const prov = "system:serviceaccount:sonic-operator-system:sonic-operator-controller-manager"
	mk := func(signer, user string, groups []string, enrollmentLabel bool) *certificatesv1.CertificateSigningRequest {
		csr := &certificatesv1.CertificateSigningRequest{Spec: certificatesv1.CertificateSigningRequestSpec{SignerName: signer, Username: user, Groups: groups}}
		if enrollmentLabel {
			csr.Labels = map[string]string{CSRLabelEnrollment: "true"}
		}
		return csr
	}
	client := certificatesv1.KubeAPIServerClientSignerName
	for _, tc := range []struct {
		name string
		csr  *certificatesv1.CertificateSigningRequest
		want CSRKind
	}{
		{"enrollment", mk(client, prov, nil, true), CSREnrollment},
		{"provisioning server without label", mk(client, prov, nil, false), CSRNotOurs},
		{"label from someone else", mk(client, "alice", []string{"system:authenticated"}, true), CSRNotOurs},
		{"switch renewal", mk(client, "switch:a:1", []string{api.SwitchIdentityGroup, "system:authenticated"}, false), CSRRenewal},
		{"switch claiming enrollment label", mk(client, "switch:a:1", []string{api.SwitchIdentityGroup}, true), CSRRenewal},
		{"other signer", mk("kubernetes.io/kubelet-serving", "switch:a:1", []string{api.SwitchIdentityGroup}, false), CSRNotOurs},
		{"kubelet", mk("kubernetes.io/kube-apiserver-client-kubelet", "system:node:n", []string{"system:nodes"}, false), CSRNotOurs},
	} {
		if got := ClassifyCSR(tc.csr, prov); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
	if got := ClassifyCSR(mk(client, "", nil, true), ""); got != CSRNotOurs {
		t.Errorf("an empty requester must never match enrollment, got %v", got)
	}
}

func renewalCSR(t *testing.T, requester, cn string, orgs ...string) *certificatesv1.CertificateSigningRequest {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	return &certificatesv1.CertificateSigningRequest{
		ObjectMeta: metav1.ObjectMeta{Name: "renew"},
		Spec: certificatesv1.CertificateSigningRequestSpec{
			Request:           []byte(csrPEM(t, key, &x509.CertificateRequest{Subject: pkix.Name{CommonName: cn, Organization: orgs}})),
			SignerName:        certificatesv1.KubeAPIServerClientSignerName,
			ExpirationSeconds: ptr.To(int32(CertificateLifetime.Seconds())),
			Usages:            []certificatesv1.KeyUsage{certificatesv1.UsageClientAuth, certificatesv1.UsageDigitalSignature},
			Username:          requester,
			Groups:            []string{api.SwitchIdentityGroup, "system:authenticated"},
		},
	}
}

func TestCheckRenewal(t *testing.T) {
	g := api.SwitchIdentityGroup
	for _, tc := range []struct {
		name   string
		csr    func() *certificatesv1.CertificateSigningRequest
		errSub string
	}{
		{"own identity", func() *certificatesv1.CertificateSigningRequest { return renewalCSR(t, "switch:a:1", "switch:a:1", g) }, ""},
		{"another switch's identity", func() *certificatesv1.CertificateSigningRequest {
			return renewalCSR(t, "switch:a:1", "switch:b:1", g)
		}, "common name"},
		{"another generation", func() *certificatesv1.CertificateSigningRequest {
			return renewalCSR(t, "switch:a:1", "switch:a:2", g)
		}, "common name"},
		{"extra group", func() *certificatesv1.CertificateSigningRequest {
			return renewalCSR(t, "switch:a:1", "switch:a:1", "sonic-operator:admins", g)
		}, "organization"},
		{"system:masters", func() *certificatesv1.CertificateSigningRequest {
			return renewalCSR(t, "switch:a:1", "switch:a:1", "system:masters")
		}, "organization"},
		{"container identity as requester", func() *certificatesv1.CertificateSigningRequest {
			return renewalCSR(t, "switch:a:1:wirelet", "switch:a:1:wirelet", g)
		}, "not a switch identity"},
		{"no lifetime", func() *certificatesv1.CertificateSigningRequest {
			c := renewalCSR(t, "switch:a:1", "switch:a:1", g)
			c.Spec.ExpirationSeconds = nil
			return c
		}, "expirationSeconds"},
		{"lifetime too long", func() *certificatesv1.CertificateSigningRequest {
			c := renewalCSR(t, "switch:a:1", "switch:a:1", g)
			c.Spec.ExpirationSeconds = ptr.To(int32((365 * 24 * time.Hour).Seconds()))
			return c
		}, "expirationSeconds"},
		{"server auth", func() *certificatesv1.CertificateSigningRequest {
			c := renewalCSR(t, "switch:a:1", "switch:a:1", g)
			c.Spec.Usages = append(c.Spec.Usages, certificatesv1.UsageServerAuth)
			return c
		}, "not allowed"},
		{"no client auth", func() *certificatesv1.CertificateSigningRequest {
			c := renewalCSR(t, "switch:a:1", "switch:a:1", g)
			c.Spec.Usages = []certificatesv1.KeyUsage{certificatesv1.UsageDigitalSignature}
			return c
		}, "client auth"},
	} {
		name, gen, err := CheckRenewal(tc.csr())
		switch {
		case tc.errSub == "" && err != nil:
			t.Errorf("%s: unexpected error %v", tc.name, err)
		case tc.errSub == "" && (name != "a" || gen != 1):
			t.Errorf("%s: got %q %d", tc.name, name, gen)
		case tc.errSub != "" && (err == nil || !strings.Contains(err.Error(), tc.errSub)):
			t.Errorf("%s: got %v, want an error containing %q", tc.name, err, tc.errSub)
		}
	}
}

func TestCheckEnrollment(t *testing.T) {
	opened := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	newSwitch := func() *api.Switch {
		return &api.Switch{
			ObjectMeta: metav1.ObjectMeta{Name: "a", UID: "uid-a"},
			Spec:       api.SwitchSpec{ProvisioningGeneration: 2, SerialNumber: "SN", MacAddress: "aa:bb:cc:00:00:01"},
			Status: api.SwitchStatus{Enrollment: &api.SwitchEnrollmentStatus{
				ProvisioningGeneration: 2,
				WindowOpenedAt:         &metav1.Time{Time: opened}, WindowExpiresAt: &metav1.Time{Time: opened.Add(DefaultWindow)},
			}},
		}
	}
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	reqPEM := csrPEM(t, key, &x509.CertificateRequest{Subject: pkix.Name{CommonName: "switch:a:2", Organization: []string{api.SwitchIdentityGroup}}})
	der, err := parseSwitchCSR(reqPEM, "a", 2)
	if err != nil {
		t.Fatal(err)
	}
	type fixture struct {
		sw     *api.Switch
		csr    *certificatesv1.CertificateSigningRequest
		secret *corev1.Secret
	}
	setup := func() fixture {
		sw := newSwitch()
		name := csrName("a", 2, WindowKey(sw), csrHash(der))
		csr := newCSR(sw, name, der, *sw.Status.Enrollment.WindowExpiresAt)
		csr.CreationTimestamp = metav1.Time{Time: opened.Add(time.Minute)}
		secret := newTokenSecret(DefaultNamespace, sw)
		encodeTokenSecret(secret, &tokenRecord{
			TokenHash: hashToken("t"), SerialNumber: "SN", MACAddress: "aa:bb:cc:00:00:01", ProvisioningGeneration: 2,
			Window: WindowKey(sw), ExpiresAt: opened.Add(DefaultWindow), IssuedAt: opened,
			RedeemedAt: opened.Add(time.Minute), CSRHash: csrHash(der), CSRName: name,
		})
		return fixture{sw, csr, secret}
	}

	f := setup()
	if d, err := CheckEnrollment(f.csr, f.sw, f.secret); err != nil || d != EnrollmentApprove {
		t.Fatalf("valid request: %v %v", d, err)
	}
	f = setup()
	f.sw.Spec.Enrollment = &api.SwitchEnrollment{Approval: api.EnrollmentApprovalManual}
	if d, err := CheckEnrollment(f.csr, f.sw, f.secret); err != nil || d != EnrollmentWaitForOperator {
		t.Fatalf("manual: %v %v", d, err)
	}

	for _, tc := range []struct {
		name   string
		mutate func(*fixture)
		errSub string
	}{
		{"generation bumped since", func(f *fixture) { f.sw.Spec.ProvisioningGeneration = 3 }, "no provisioning window"},
		{"window reopened since", func(f *fixture) {
			f.sw.Status.Enrollment.WindowOpenedAt = &metav1.Time{Time: opened.Add(time.Hour)}
			f.sw.Status.Enrollment.WindowExpiresAt = &metav1.Time{Time: opened.Add(time.Hour + DefaultWindow)}
		}, "earlier provisioning window"},
		{"created after the window", func(f *fixture) {
			f.csr.CreationTimestamp = metav1.Time{Time: opened.Add(DefaultWindow + time.Second)}
		}, "after the provisioning window"},
		{"no token", func(f *fixture) { f.secret = nil }, "no join token"},
		{"token of another switch", func(f *fixture) { f.secret.OwnerReferences[0].UID = "other" }, "no join token"},
		{"different request under the redeemed name", func(f *fixture) {
			other, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
			f.csr.Spec.Request = []byte(csrPEM(t, other, &x509.CertificateRequest{Subject: pkix.Name{CommonName: "switch:a:2", Organization: []string{api.SwitchIdentityGroup}}}))
		}, "not the one"},
		{"different name", func(f *fixture) { f.csr.Name = "something-else" }, "not the one"},
		{"annotation names another switch", func(f *fixture) { f.csr.Annotations[CSRAnnotationSwitch] = "b" }, "names switch"},
		{"lifetime too long", func(f *fixture) { f.csr.Spec.ExpirationSeconds = ptr.To(int32(400 * 24 * 3600)) }, "expirationSeconds"},
		{"switch being deleted", func(f *fixture) { f.sw.DeletionTimestamp = &metav1.Time{Time: opened} }, "being deleted"},
	} {
		f := setup()
		tc.mutate(&f)
		_, err := CheckEnrollment(f.csr, f.sw, f.secret)
		if err == nil || !strings.Contains(err.Error(), tc.errSub) {
			t.Errorf("%s: got %v, want an error containing %q", tc.name, err, tc.errSub)
		}
	}
}
