// SPDX-License-Identifier: Apache-2.0

package enrollment

import (
	"bytes"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"net/url"
	"regexp"
)

// BootstrapPath is where the generated ZTP script writes the bootstrap on
// the switch, readable by root only.
const BootstrapPath = "/etc/sonic-operator/enrollment/bootstrap.json"

// Bootstrap is what the generated ZTP script hands to the switchlet. It
// holds a single-use join token and public trust material, never a
// Kubernetes credential.
type Bootstrap struct {
	// Switch is the name of the Switch object.
	Switch string `json:"switch"`
	// ObjectName is the name of the switch's SwitchConfig, Secret, Lease and
	// SwitchCommand for this identity. Empty means the name of the switch, as
	// in every bootstrap of v0.2.0-beta.1 and earlier.
	ObjectName string `json:"objectName,omitempty"`
	// ProvisioningGeneration is the generation the token was issued for.
	ProvisioningGeneration int64 `json:"provisioningGeneration"`
	// Username is the identity the switch asks to be certified as.
	Username string `json:"username"`
	// Group is the single organization of the certificate request.
	Group string `json:"group"`
	// JoinToken is redeemed once at EnrollURL.
	JoinToken string `json:"joinToken"`
	// EnrollURL is the provisioning server's enrollment endpoint.
	EnrollURL string `json:"enrollURL"`
	// CertificateURL is the prefix under which the signed certificate is
	// served, followed by the CertificateSigningRequest name.
	CertificateURL string `json:"certificateURL"`
	// RenewalCertificateSigningRequest is the fixed name under which the
	// switchlet creates its renewal request with its current certificate.
	// It can read that request back to collect the certificate, and delete
	// it to renew again; no other name is approved.
	RenewalCertificateSigningRequest string `json:"renewalCertificateSigningRequest"`
	// APIServer is the kube-apiserver URL the switchlet connects to.
	APIServer string `json:"apiServer"`
	// APIServerCABundle is the PEM CA bundle that verifies APIServer.
	APIServerCABundle string `json:"apiServerCABundle"`
	// EnrollCABundle is the PEM CA bundle that verifies EnrollURL and
	// CertificateURL, in place of the switch's system trust store. Empty
	// means the system trust store. It is never used for APIServer.
	EnrollCABundle string `json:"enrollCABundle,omitempty"`
	// Switchlet identifies the switchlet artifact to install.
	Switchlet *SwitchletArtifact `json:"switchlet,omitempty"`
}

// Objects returns the name of the switch's own objects for the bootstrap's
// identity.
func (b *Bootstrap) Objects() string {
	if b.ObjectName == "" {
		return b.Switch
	}
	return b.ObjectName
}

// SwitchletArtifact identifies the switchlet artifact the bootstrap installs.
type SwitchletArtifact struct {
	// URL the artifact is downloaded from.
	URL string `json:"url,omitempty"`
	// Digest is the artifact's content digest, sha256:<hex>.
	Digest string `json:"digest"`
	// SigningKey is the PEM public key the artifact signature is verified with.
	SigningKey string `json:"signingKey,omitempty"`
}

var digestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// Validate checks the static parts of the bootstrap configuration.
func (a *SwitchletArtifact) Validate() error {
	if !digestPattern.MatchString(a.Digest) {
		return fmt.Errorf("switchlet artifact digest %q is not sha256:<64 lower-case hex digits>", a.Digest)
	}
	if a.URL != "" {
		if _, err := url.ParseRequestURI(a.URL); err != nil {
			return fmt.Errorf("switchlet artifact URL: %w", err)
		}
	}
	if a.SigningKey != "" {
		block, _ := pem.Decode([]byte(a.SigningKey))
		if block == nil {
			return fmt.Errorf("switchlet artifact signing key is not PEM")
		}
		if _, err := x509.ParsePKIXPublicKey(block.Bytes); err != nil {
			return fmt.Errorf("switchlet artifact signing key: %w", err)
		}
	}
	return nil
}

// ParseCABundle returns the certificates of a PEM CA bundle. The bundle is
// handed to switches, so a block that is not a certificate, such as a private
// key, is refused, and so is one that cannot be read.
func ParseCABundle(bundle []byte) ([]*x509.Certificate, error) {
	var certs []*x509.Certificate
	blocks := bytes.Count(bundle, []byte("-----BEGIN "))
	for rest := bundle; ; {
		var block *pem.Block
		if block, rest = pem.Decode(rest); block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			return nil, fmt.Errorf("the CA bundle holds a PEM block %q; it must hold certificates only", block.Type)
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("certificate %d of the CA bundle: %w", len(certs)+1, err)
		}
		certs = append(certs, cert)
	}
	if len(certs) == 0 {
		return nil, fmt.Errorf("the CA bundle contains no PEM certificate")
	}
	if len(certs) != blocks {
		return nil, fmt.Errorf("the CA bundle has %d PEM blocks, but only %d can be read", blocks, len(certs))
	}
	return certs, nil
}

// ValidateAPIServer checks the API server URL and CA bundle.
func ValidateAPIServer(apiServer string, caBundle []byte) error {
	u, err := url.Parse(apiServer)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return fmt.Errorf("API server address %q must be an https URL", apiServer)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caBundle) {
		return fmt.Errorf("API server CA bundle contains no PEM certificate")
	}
	return nil
}
