// SPDX-License-Identifier: Apache-2.0

package enrollment

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"strconv"

	certificatesv1 "k8s.io/api/certificates/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

// Labels and annotations on enrollment CertificateSigningRequests. The
// approver reads them together with the Switch; they are informational and
// never sufficient on their own.
const (
	CSRLabelEnrollment                  = "sonic.k8c.io/enrollment"
	labelTrue                           = "true"
	CSRAnnotationSwitch                 = "sonic.k8c.io/switch"
	CSRAnnotationProvisioningGeneration = "sonic.k8c.io/provisioning-generation"
	CSRAnnotationApproval               = "sonic.k8c.io/enrollment-approval"
	CSRAnnotationWindowExpiresAt        = "sonic.k8c.io/provisioning-window-expires-at"

	maxCSRBytes = 16 << 10
)

// parseSwitchCSR parses a PEM PKCS#10 request and checks that it asks for
// exactly the switch identity of the given generation, with a sound key and
// nothing else: no SANs, no further subject fields, no extensions.
func parseSwitchCSR(pemData string, switchName string, generation int64) ([]byte, error) {
	if len(pemData) > maxCSRBytes {
		return nil, fmt.Errorf("certificate request is larger than %d bytes", maxCSRBytes)
	}
	block, rest := pem.Decode([]byte(pemData))
	if block == nil || block.Type != "CERTIFICATE REQUEST" {
		return nil, fmt.Errorf("certificate request is not a PEM CERTIFICATE REQUEST block")
	}
	if len(bytes.TrimSpace(rest)) != 0 {
		return nil, fmt.Errorf("certificate request has trailing data")
	}
	req, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parsing certificate request: %w", err)
	}
	if err := req.CheckSignature(); err != nil {
		return nil, fmt.Errorf("certificate request signature: %w", err)
	}
	wantCN := api.SwitchIdentityUsername(switchName, generation)
	if req.Subject.CommonName != wantCN {
		return nil, fmt.Errorf("certificate request common name %q, want %q", req.Subject.CommonName, wantCN)
	}
	if len(req.Subject.Organization) != 1 || req.Subject.Organization[0] != api.SwitchIdentityGroup {
		return nil, fmt.Errorf("certificate request organization %q, want exactly [%q]", req.Subject.Organization, api.SwitchIdentityGroup)
	}
	s := req.Subject
	if len(s.Country)+len(s.OrganizationalUnit)+len(s.Locality)+len(s.Province)+len(s.StreetAddress)+len(s.PostalCode)+len(s.ExtraNames) != 0 || s.SerialNumber != "" {
		return nil, fmt.Errorf("certificate request subject has fields other than CN and O")
	}
	if len(req.DNSNames)+len(req.EmailAddresses)+len(req.IPAddresses)+len(req.URIs) != 0 {
		return nil, fmt.Errorf("certificate request must not carry subject alternative names")
	}
	if len(req.Extensions) != 0 {
		return nil, fmt.Errorf("certificate request must not carry extensions")
	}
	switch k := req.PublicKey.(type) {
	case *ecdsa.PublicKey:
		if k.Curve != elliptic.P256() && k.Curve != elliptic.P384() {
			return nil, fmt.Errorf("certificate request uses an unsupported elliptic curve")
		}
	case ed25519.PublicKey:
	case *rsa.PublicKey:
		if k.N.BitLen() < 2048 {
			return nil, fmt.Errorf("certificate request RSA key is shorter than 2048 bits")
		}
	default:
		return nil, fmt.Errorf("certificate request uses an unsupported key type %T", req.PublicKey)
	}
	return block.Bytes, nil
}

func csrHash(der []byte) string {
	sum := sha256.Sum256(der)
	return hex.EncodeToString(sum[:])
}

// csrName is deterministic per switch, window and request, so that a retried
// redemption of the same request finds the same object, while re-enrollment
// with the same key in a later window gets a new one.
func csrName(switchName string, generation int64, window, hash string) string {
	name := switchName
	// Keep within the 253 characters of a DNS subdomain.
	if len(name) > 200 {
		name = name[:200]
	}
	sum := sha256.Sum256([]byte(window + "\x00" + hash))
	return fmt.Sprintf("sonic-switch-%s-g%d-%s", name, generation, hex.EncodeToString(sum[:])[:12])
}

// newCSR builds the CertificateSigningRequest for a redeemed join token.
func newCSR(sw *api.Switch, name string, der []byte, windowExpires metav1.Time) *certificatesv1.CertificateSigningRequest {
	return &certificatesv1.CertificateSigningRequest{
		ObjectMeta: metav1.ObjectMeta{
			Name:   name,
			Labels: map[string]string{CSRLabelEnrollment: labelTrue},
			Annotations: map[string]string{
				CSRAnnotationSwitch:                 sw.Name,
				CSRAnnotationProvisioningGeneration: strconv.FormatInt(sw.Spec.ProvisioningGeneration, 10),
				CSRAnnotationApproval:               string(Approval(sw)),
				CSRAnnotationWindowExpiresAt:        windowExpires.UTC().Format("2006-01-02T15:04:05Z"),
			},
		},
		Spec: certificatesv1.CertificateSigningRequestSpec{
			Request:           pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der}),
			SignerName:        certificatesv1.KubeAPIServerClientSignerName,
			ExpirationSeconds: ptr.To(int32(CertificateLifetime.Seconds())),
			Usages:            []certificatesv1.KeyUsage{certificatesv1.UsageClientAuth},
		},
	}
}
