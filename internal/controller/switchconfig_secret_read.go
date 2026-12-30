// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strings"
	"syscall"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

// secretReadError says that a referenced Secret could not be read, so nothing
// is known about it. A Secret that does not exist is another error: that is
// known. The text is fixed and stable: it carries neither the content of the
// Secret nor the text of the original error, which might, and a retry that
// fails in the same way does not change a condition.
type secretReadError struct {
	namespace, name string
	why             string
}

func (e *secretReadError) Error() string {
	return fmt.Sprintf("Secret %s/%s cannot be read: %s", e.namespace, e.name, e.why)
}

// secretMissing reports whether kube-apiserver said that the Secret does not
// exist. A 404 that is not an answer of the Kubernetes API, for example the
// "404 page not found" of a proxy, says nothing about the Secret.
func secretMissing(err error) bool {
	return apierrors.IsNotFound(err) && !notFromKubernetes(err)
}

// notFromKubernetes reports whether err is an answer without the status
// object that the Kubernetes API sends.
func notFromKubernetes(err error) bool {
	return apierrors.HasStatusCause(err, metav1.CauseTypeUnexpectedServerResponse)
}

// errorTypes returns the Go types of err and of the errors it wraps. Unlike
// their texts they can be logged: they carry nothing of a request or answer.
func errorTypes(err error) string {
	var types []string
	for ; err != nil && len(types) < 10; err = errors.Unwrap(err) {
		types = append(types, fmt.Sprintf("%T", err))
	}
	return strings.Join(types, " > ")
}

// certificateRejected reports whether the TLS certificate of kube-apiserver
// was not accepted.
func certificateRejected(err error) bool {
	var (
		verification *tls.CertificateVerificationError
		authority    x509.UnknownAuthorityError
		hostname     x509.HostnameError
		invalid      x509.CertificateInvalidError
	)
	return errors.As(err, &verification) || errors.As(err, &authority) || errors.As(err, &hostname) || errors.As(err, &invalid)
}

func newSecretReadError(ref api.HostSecretKeyReference, err error) error {
	e := &secretReadError{namespace: ref.Namespace, name: ref.Name}
	var (
		status  apierrors.APIStatus
		network net.Error
		dns     *net.DNSError
	)
	switch {
	case errors.As(err, &dns):
		e.why = "the host name of kube-apiserver could not be resolved (DNS)"
	case certificateRejected(err):
		e.why = "the TLS certificate of kube-apiserver was not accepted. Check its validity, its host names and the CA the manager uses"
	case errors.Is(err, syscall.ECONNREFUSED):
		e.why = "kube-apiserver refused the connection"
	case apierrors.IsTimeout(err), apierrors.IsServerTimeout(err), errors.Is(err, context.DeadlineExceeded), errors.As(err, &network) && network.Timeout():
		e.why = "the request to kube-apiserver timed out"
	case notFromKubernetes(err) && errors.As(err, &status) && slices.Contains([]int32{http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound}, status.Status().Code):
		e.why = fmt.Sprintf("the answer with HTTP status %d is not one of the Kubernetes API. Check the proxy or load balancer in front of kube-apiserver", status.Status().Code)
	case apierrors.IsForbidden(err):
		e.why = fmt.Sprintf("Forbidden: the manager may not get it. Allow the manager's service account the verb get on Secrets in namespace %s", ref.Namespace)
	case apierrors.IsUnauthorized(err):
		e.why = "Unauthorized: kube-apiserver does not accept the manager's credentials"
	case errors.As(err, &status):
		e.why = fmt.Sprintf("kube-apiserver answered with an error: %s (HTTP status %d)", status.Status().Reason, status.Status().Code)
	default:
		e.why = "kube-apiserver could not be reached, or its answer could not be used"
	}
	return e
}

// unreadableSecret returns why the compilation is incomplete because a
// referenced Secret could not be read, naming the object that refers to it,
// or "".
func unreadableSecret(result compileResult) string {
	var found []string
	for id, o := range result.Outcomes {
		if o.Reason == compiledReasonSecretReadFailed {
			found = append(found, id+": "+o.Message)
		}
	}
	if len(found) == 0 {
		return ""
	}
	return slices.Min(found)
}

// secretNotRead keeps the previous SwitchConfig because a referenced Secret
// could not be read. Leaving out the object that refers to it would tell the
// switch that its settings are no longer declared, and the switch would give
// up its claim on them. The error it returns makes the controller try again
// with backoff.
func (r *SwitchConfigReconciler) secretNotRead(ctx context.Context, sw *api.Switch, sources []compileSource, result compileResult, current *api.SwitchConfig, exists bool, why string) error {
	keeps := "no SwitchConfig is written"
	if exists {
		keeps = fmt.Sprintf("SwitchConfig %s/%s keeps generation %d", current.Namespace, current.Name, current.Generation)
	}
	message := truncateMessage(fmt.Sprintf("%s. Until it can be read, %s and no change reaches the switch", why, keeps))
	errs := []error{errors.New(message)}
	if exists && !controlledByOtherSwitch(current, sw) {
		// The switch goes on with the generation it has: its progress stays
		// visible while the next one is held.
		errs = append(errs, r.setSwitchGenerations(ctx, sw, current))
	}
	_, err := r.reject(ctx, sw, sources, result, current, compiledReasonSecretReadFailed, message)
	return errors.Join(append(errs, err)...)
}

// switchConfigRateLimiter is the default backoff of controller-runtime with a
// lower ceiling. No event tells that a Secret can be read again, so after a
// long failure a switch would otherwise wait up to 17 minutes.
func switchConfigRateLimiter() workqueue.TypedRateLimiter[reconcile.Request] {
	return workqueue.NewTypedItemExponentialFailureRateLimiter[reconcile.Request](5*time.Millisecond, switchConfigSecretResync)
}
