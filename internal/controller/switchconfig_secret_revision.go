// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"bytes"
	"context"
	"fmt"
	"strconv"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	switchutil "github.com/kubermatic-labs/sonic-operator/internal/switch_util"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// switchSecretRevisionAnnotation on a switch's own Secret counts the changes
// of its values. It is written in the same update as the values, so that a
// compiler that stops between writing the Secret and the SwitchConfig still
// knows afterwards that the SwitchConfig lags behind.
const switchSecretRevisionAnnotation = "sonic.k8c.io/secret-revision"

// secretRevisions are the revisions of the values of one compilation.
type secretRevisions struct {
	// values is the revision writeSecret records with the values.
	values int64
	// spec is the desired spec.secretRevision.
	spec int64
}

// secretRevisions compares the values of the keys the compiled spec refers
// to with the switch's own Secret. A value that is missing there or differs
// is the next revision; otherwise the recorded one stands. The revision is a
// count: it says that a value changed, and nothing about the value.
//
// Nothing is written here, so a change that the staged rollout or a pause
// holds back keeps the same revision, and the same SwitchConfig revision,
// until it is released; a change that is taken back first is no change.
//
// Only a switchlet gets a new generation from it. Push delivery compares the
// Secrets itself and keeps the spec's revision; the count goes on in the
// Secret, so that a switch that moves to the switchlet does not miss one.
func (r *SwitchConfigReconciler) secretRevisions(ctx context.Context, sw *api.Switch, current *api.SwitchConfig, values map[string][]byte) (secretRevisions, error) {
	if len(values) == 0 {
		return secretRevisions{}, nil
	}
	secret := &corev1.Secret{}
	if err := r.reader().Get(ctx, client.ObjectKey{Namespace: r.namespace(), Name: sw.Name}, secret); err != nil && !apierrors.IsNotFound(err) {
		return secretRevisions{}, fmt.Errorf("get switch Secret: %w", err)
	}
	revision := max(recordedSecretRevision(secret), current.Spec.SecretRevision)
	for key, value := range values {
		if have, ok := secret.Data[key]; !ok || !bytes.Equal(have, value) {
			revision++
			break
		}
	}
	out := secretRevisions{values: revision, spec: revision}
	if !switchutil.DeliveredBySwitchlet(sw) {
		out.spec = current.Spec.SecretRevision
	}
	return out, nil
}

// recordedSecretRevision returns the revision recorded on a switch's Secret,
// or 0.
func recordedSecretRevision(secret *corev1.Secret) int64 {
	n, err := strconv.ParseInt(secret.Annotations[switchSecretRevisionAnnotation], 10, 64)
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// secretRevisionAnnotations returns annotations with revision recorded; 0
// records nothing.
func secretRevisionAnnotations(annotations map[string]string, revision int64) map[string]string {
	if revision <= 0 {
		return annotations
	}
	if annotations == nil {
		annotations = map[string]string{}
	}
	annotations[switchSecretRevisionAnnotation] = strconv.FormatInt(revision, 10)
	return annotations
}
