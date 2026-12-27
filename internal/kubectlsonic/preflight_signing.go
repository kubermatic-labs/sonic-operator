// SPDX-License-Identifier: Apache-2.0

package kubectlsonic

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	certificatesv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/kubermatic-labs/sonic-operator/internal/enrollment"
)

// signingTestPrefix starts the name of the test request and of the user it
// asks for. It is neither a switch identity (switch:...) nor a name reserved
// for renewals (sonic-switch-renewal-...), so the CSR approver leaves the
// request alone. A random suffix follows, so that no binding can name the
// user.
const signingTestPrefix = "kubectl-sonic-preflight-"

// lifetimeTolerance is how much less than the requested lifetime still
// counts: signers backdate notBefore, by 5 minutes in Kubernetes.
const lifetimeTolerance = time.Hour

// checkSigning has the cluster sign a certificate and reads the lifetime
// from it. It creates the only object preflight ever creates; leftover is an
// error if that could not be deleted again.
func (p *preflight) checkSigning(ctx context.Context) (result finding, leftover error) {
	if !p.flags.signTest {
		return notChecked("this check creates and approves a CertificateSigningRequest, which was not asked for",
			"repeat with --sign-test-certificate; the request is for a user without permissions and is deleted again"), nil
	}
	suffix := make([]byte, 8)
	if _, err := rand.Read(suffix); err != nil {
		return unreadable("generating a name", err), nil
	}
	name := signingTestPrefix + hex.EncodeToString(suffix)

	missing, err := p.missingSigningPermissions(ctx, name)
	if err != nil {
		return unreadable("checking your permissions", err), nil
	}
	if len(missing) > 0 {
		return notChecked("no permission to "+strings.Join(missing, ", "), "run preflight as a user who may do this, for example a cluster administrator"), nil
	}

	// The key exists only in this function. Neither it nor the certificate
	// is written anywhere or put into an error.
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return unreadable("generating a key", err), nil
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: name}}, key)
	if err != nil {
		return unreadable("creating the certificate request", err), nil
	}

	// Nothing is printed from the create until the request is gone: a write to
	// a closed pipe would end the process and leave the request behind.
	_, _ = fmt.Fprintf(p.out, "creating and approving CertificateSigningRequest %s, which is deleted again\n\n", name)
	if ctx.Err() != nil {
		return notChecked("interrupted", "run preflight again"), nil
	}

	// The create is not cancelled by a signal: a request that was cancelled
	// on this side can still be carried out by kube-apiserver afterwards.
	createCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), preflightRequestTimeout)
	defer cancel()
	expiration := int32(enrollment.CertificateLifetime / time.Second)
	csr, err := p.kube.CertificatesV1().CertificateSigningRequests().Create(createCtx, &certificatesv1.CertificateSigningRequest{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{"app.kubernetes.io/managed-by": "kubectl-sonic-preflight"}},
		Spec: certificatesv1.CertificateSigningRequestSpec{
			Request:           pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der}),
			SignerName:        certificatesv1.KubeAPIServerClientSignerName,
			ExpirationSeconds: &expiration,
			Usages:            []certificatesv1.KeyUsage{certificatesv1.UsageDigitalSignature, certificatesv1.UsageClientAuth},
		},
	}, metav1.CreateOptions{})
	if err != nil {
		if !createRefused(err) {
			// The answer was lost, not the request: it may exist.
			leftover = p.deleteSigningTest(ctx, name, p.settle)
		}
		return unreadable("creating the CertificateSigningRequest", err), leftover
	}
	defer func() { leftover = p.deleteSigningTest(ctx, name, 0) }()

	if f := p.approveSigningTest(ctx, csr); f != nil {
		return *f, nil
	}
	return p.awaitCertificate(ctx, csr, key), nil
}

// createRefused reports whether kube-apiserver answered that it did not
// create the object. Any other error leaves that open.
func createRefused(err error) bool {
	return apierrors.IsForbidden(err) || apierrors.IsUnauthorized(err) || apierrors.IsInvalid(err) || apierrors.IsBadRequest(err) ||
		apierrors.IsAlreadyExists(err) || apierrors.IsNotFound(err) || apierrors.IsTooManyRequests(err)
}

// missingSigningPermissions returns what the user may not do of everything
// the check needs. Without the permission to delete the request, for
// example, it must not be created.
func (p *preflight) missingSigningPermissions(ctx context.Context, name string) ([]string, error) {
	var missing []string
	for _, a := range []authorizationv1.ResourceAttributes{
		{Verb: "create", Resource: "certificatesigningrequests"},
		{Verb: "get", Resource: "certificatesigningrequests", Name: name},
		{Verb: "delete", Resource: "certificatesigningrequests", Name: name},
		{Verb: "update", Resource: "certificatesigningrequests", Subresource: "approval", Name: name},
		{Verb: "approve", Resource: "signers", Name: certificatesv1.KubeAPIServerClientSignerName},
	} {
		a.Group = certificatesv1.GroupName
		// A review is answered, never stored.
		review, err := p.kube.AuthorizationV1().SelfSubjectAccessReviews().Create(ctx, &authorizationv1.SelfSubjectAccessReview{
			Spec: authorizationv1.SelfSubjectAccessReviewSpec{ResourceAttributes: &a},
		}, metav1.CreateOptions{})
		if err != nil {
			return nil, err
		}
		if review.Status.Allowed {
			continue
		}
		what := a.Verb + " " + a.Resource
		if a.Subresource != "" {
			what += "/" + a.Subresource
		}
		if a.Resource == "signers" {
			what += " " + a.Name
		}
		missing = append(missing, what)
	}
	return missing, nil
}

// approveSigningTest approves the request preflight created, and returns a
// finding if it could not.
func (p *preflight) approveSigningTest(ctx context.Context, csr *certificatesv1.CertificateSigningRequest) *finding {
	csrs := p.kube.CertificatesV1().CertificateSigningRequests()
	uid := csr.UID
	for attempt := 1; ; attempt++ {
		if f := deniedOrReplaced(csr, uid); f != nil {
			return f
		}
		if enrollment.IsApproved(csr) {
			return nil
		}
		csr.Status.Conditions = append(csr.Status.Conditions, certificatesv1.CertificateSigningRequestCondition{
			Type: certificatesv1.CertificateApproved, Status: corev1.ConditionTrue, Reason: "KubectlSonicPreflight",
			Message: "Approved by kubectl sonic preflight to test signing; the request is deleted again",
		})
		_, err := csrs.UpdateApproval(ctx, csr.Name, csr, metav1.UpdateOptions{})
		if err == nil {
			return nil
		}
		if apierrors.IsConflict(err) && attempt < 5 {
			// Someone else wrote to it: look again before approving.
			if csr, err = csrs.Get(ctx, csr.Name, metav1.GetOptions{}); err == nil {
				continue
			}
		}
		f := interruptedOr(ctx, unreadable("approving the CertificateSigningRequest", err))
		return &f
	}
}

func deniedOrReplaced(csr *certificatesv1.CertificateSigningRequest, uid types.UID) *finding {
	var f finding
	switch {
	case csr.UID != uid:
		f = notChecked("someone else replaced the CertificateSigningRequest", "find out what does this, and run preflight again")
	case enrollment.IsDenied(csr):
		f = notChecked("something in the cluster denied the CertificateSigningRequest: "+conditionText(csr, certificatesv1.CertificateDenied),
			"find out which controller or policy denies it; it may deny the requests of switches too")
	default:
		return nil
	}
	return &f
}

func conditionText(csr *certificatesv1.CertificateSigningRequest, t certificatesv1.RequestConditionType) string {
	for _, c := range csr.Status.Conditions {
		if c.Type == t {
			return c.Reason + ": " + c.Message
		}
	}
	return ""
}

func interruptedOr(ctx context.Context, f finding) finding {
	if ctx.Err() != nil {
		return notChecked("interrupted", "run preflight again")
	}
	return f
}

// awaitCertificate waits for the signer and checks what it issued.
func (p *preflight) awaitCertificate(ctx context.Context, csr *certificatesv1.CertificateSigningRequest, key *ecdsa.PrivateKey) finding {
	const do = "the control plane must sign for " + certificatesv1.KubeAPIServerClientSignerName +
		" (in Kubernetes: the csrsigning controller of kube-controller-manager, with its --cluster-signing flags); some managed control planes do not, and no switch can enroll there"
	deadline := time.NewTimer(p.signingTimeout)
	defer deadline.Stop()
	tick := time.NewTicker(p.interval)
	defer tick.Stop()
	var readErr error
	for {
		var cur *certificatesv1.CertificateSigningRequest
		cur, readErr = p.kube.CertificatesV1().CertificateSigningRequests().Get(ctx, csr.Name, metav1.GetOptions{})
		if readErr == nil {
			if f := deniedOrReplaced(cur, csr.UID); f != nil {
				return *f
			}
			if enrollment.IsFailed(cur) {
				return notMet("the signer refused the request: "+conditionText(cur, certificatesv1.CertificateFailed), do)
			}
			if len(cur.Status.Certificate) > 0 {
				return checkCertificate(cur, key)
			}
		} else if apierrors.IsNotFound(readErr) {
			return notChecked("someone else deleted the CertificateSigningRequest before it was signed", "find out what does this, and run preflight again")
		}
		select {
		case <-ctx.Done():
			return interruptedOr(ctx, finding{})
		case <-deadline.C:
			if readErr != nil {
				return unreadable("reading the CertificateSigningRequest", readErr)
			}
			return notMet(fmt.Sprintf("the approved request was not signed within %s", p.signingTimeout), do)
		case <-tick.C:
		}
	}
}

// checkCertificate checks the certificate itself: the request says only
// what was asked for.
func checkCertificate(csr *certificatesv1.CertificateSigningRequest, key *ecdsa.PrivateKey) finding {
	const do = "check what signs for " + certificatesv1.KubeAPIServerClientSignerName + " in this cluster"
	block, _ := pem.Decode(csr.Status.Certificate)
	if block == nil {
		return notMet("the signer returned something that is not a PEM certificate", do)
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return notMet("the signer returned a certificate that does not parse", do)
	}
	if !key.PublicKey.Equal(cert.PublicKey) || cert.Subject.CommonName != csr.Name || len(cert.Subject.Organization) != 0 ||
		!slices.Contains(cert.ExtKeyUsage, x509.ExtKeyUsageClientAuth) {
		return notMet("the signer returned a certificate for another key, subject or usage than requested", do)
	}
	// Backdating is not lifetime: count from when the request was created,
	// on kube-apiserver's clock, unless the certificate starts later.
	start := cert.NotBefore
	if csr.CreationTimestamp.After(start) {
		start = csr.CreationTimestamp.Time
	}
	lifetime := cert.NotAfter.Sub(start)
	found := fmt.Sprintf("a certificate valid from %s to %s, %.1f days from the request",
		cert.NotBefore.UTC().Format(time.RFC3339), cert.NotAfter.UTC().Format(time.RFC3339), lifetime.Hours()/24)
	if lifetime < enrollment.CertificateLifetime-lifetimeTolerance {
		return notMet(found+"; 30 days were requested",
			"raise --cluster-signing-duration of kube-controller-manager to at least 720h, and check that the CA certificate it signs with is valid for longer than that")
	}
	if lifetime > enrollment.CertificateLifetime+lifetimeTolerance {
		found += "; 30 days were requested, so the signer ignores the requested lifetime"
	}
	return met(found)
}

// deleteSigningTest deletes the test request and looks that it is gone. It
// runs also after an interrupt, for at most cleanupTimeout. The name is
// random and was announced as preflight's own, so whatever has it is
// preflight's. The request must stay absent for settle.
func (p *preflight) deleteSigningTest(ctx context.Context, name string, settle time.Duration) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), p.cleanupTimeout)
	defer cancel()
	csrs := p.kube.CertificatesV1().CertificateSigningRequests()
	var absentSince time.Time
	for {
		err := csrs.Delete(ctx, name, metav1.DeleteOptions{})
		if err == nil || apierrors.IsNotFound(err) {
			_, err = csrs.Get(ctx, name, metav1.GetOptions{})
			if err == nil {
				err = errors.New("it still exists after the deletion")
			}
		}
		if apierrors.IsNotFound(err) {
			if absentSince.IsZero() {
				absentSince = time.Now()
			}
			if time.Since(absentSince) >= settle {
				return nil
			}
		} else {
			absentSince = time.Time{}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("CertificateSigningRequest %s may still exist: %w; delete it with: kubectl delete csr %s --ignore-not-found", name, err, name)
		case <-time.After(min(p.interval, time.Second)):
		}
	}
}
