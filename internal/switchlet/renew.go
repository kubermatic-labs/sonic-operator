// SPDX-License-Identifier: Apache-2.0

package switchlet

import (
	"context"
	"crypto"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"time"

	certificatesv1 "k8s.io/api/certificates/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/utils/ptr"

	"github.com/kubermatic-labs/sonic-operator/internal/enrollment"
)

// RenewalCSRName is the fixed name of a switch identity's renewal
// CertificateSigningRequest. It is derived from the identity, so the
// switch reuses one name for every renewal attempt of one identity, and a
// per-switch grant can name it.
func RenewalCSRName(username string) string {
	sum := sha256.Sum256([]byte(username))
	return "sonic-switch-renewal-" + hex.EncodeToString(sum[:])[:20]
}

// ErrRenewalUnreadable means the renewal request was created, but the
// switch may not read it back, so it cannot collect the certificate. Until
// the cluster grants the switch get on its own renewal request (see
// docs/design/target-architecture-revised.md, "The switchlet"), the switch
// keeps its current certificate and re-enrolls through a new provisioning
// window when it expires.
var ErrRenewalUnreadable = errors.New("the renewal CertificateSigningRequest cannot be read back with the switch's identity")

// errRenewalPending means the request is not issued yet.
var errRenewalPending = errors.New("renewal request is pending")

// renew runs one renewal attempt: it creates the renewal request for the
// pending renewal key if there is none, and collects the certificate once it
// is issued. It returns the PEM certificate chain.
func renew(ctx context.Context, cs kubernetes.Interface, creds *Credentials, username string, lifetime time.Duration) ([]byte, error) {
	key, err := creds.RenewalKey()
	if err != nil {
		return nil, err
	}
	csrPEM, err := CertificateRequest(key, username)
	if err != nil {
		return nil, err
	}
	name := RenewalCSRName(username)
	csrs := cs.CertificatesV1().CertificateSigningRequests()
	seconds := int32(lifetime / time.Second)
	if lifetime > enrollment.CertificateLifetime || lifetime <= 0 {
		seconds = int32(enrollment.CertificateLifetime / time.Second)
	}
	if lifetime < enrollment.MinCertificateLifetime {
		seconds = int32(enrollment.MinCertificateLifetime / time.Second)
	}
	req := &certificatesv1.CertificateSigningRequest{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: certificatesv1.CertificateSigningRequestSpec{
			Request:           csrPEM,
			SignerName:        certificatesv1.KubeAPIServerClientSignerName,
			ExpirationSeconds: ptr.To(seconds),
			Usages:            []certificatesv1.KeyUsage{certificatesv1.UsageDigitalSignature, certificatesv1.UsageClientAuth},
		},
	}
	_, err = csrs.Create(ctx, req, metav1.CreateOptions{})
	if err != nil && !apierrors.IsAlreadyExists(err) {
		return nil, fmt.Errorf("create renewal request %s: %w", name, err)
	}
	current, err := csrs.Get(ctx, name, metav1.GetOptions{})
	switch {
	case apierrors.IsForbidden(err):
		return nil, fmt.Errorf("%w (%s): %v", ErrRenewalUnreadable, name, err)
	case err != nil:
		return nil, fmt.Errorf("read renewal request %s: %w", name, err)
	}
	if !requestForKey(current.Spec.Request, key.Public()) {
		// An earlier attempt with a key the switch no longer holds. The
		// switch may delete its own renewal request where the cluster
		// grants that; otherwise the approver or the CSR garbage collector
		// frees the name.
		_ = csrs.Delete(ctx, name, metav1.DeleteOptions{})
		return nil, fmt.Errorf("renewal request %s was created for another key", name)
	}
	for _, c := range current.Status.Conditions {
		if (c.Type == certificatesv1.CertificateDenied || c.Type == certificatesv1.CertificateFailed) && c.Status != "False" {
			// A denied request keeps its name until the approver deletes
			// it; the next attempt creates a new one.
			return nil, fmt.Errorf("renewal request %s was %s: %s", name, c.Type, c.Message)
		}
	}
	if len(current.Status.Certificate) == 0 {
		return nil, errRenewalPending
	}
	return current.Status.Certificate, nil
}

// requestForKey reports whether the PEM certificate request is for pub.
func requestForKey(requestPEM []byte, pub crypto.PublicKey) bool {
	block, _ := pem.Decode(requestPEM)
	if block == nil {
		return false
	}
	req, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil {
		return false
	}
	k, ok := req.PublicKey.(interface{ Equal(crypto.PublicKey) bool })
	return ok && k.Equal(pub)
}
