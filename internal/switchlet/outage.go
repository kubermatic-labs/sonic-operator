// SPDX-License-Identifier: Apache-2.0

package switchlet

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

// Reachable is the transaction engine's check after it rolled back a
// generation that could not be confirmed: it reads the SwitchConfig over a
// new connection and returns nil if kube-apiserver answered. A refusal (a
// 4xx answer) is an answer: the path works, and the refusal is not an outage.
func (s *Switchlet) Reachable(ctx context.Context) error {
	k, err := newKubeClients(s.cfg.Endpoint, s.cfg.Credentials, s.cfg.RequestTimeout)
	if err != nil {
		return err
	}
	defer k.close()
	err = k.switchConfigs.Get().Namespace(s.cfg.Namespace).Resource("switchconfigs").Name(s.cfg.ObjectName).Do(ctx).Into(&api.SwitchConfig{})
	if err == nil || answered(err) {
		return nil
	}
	return fmt.Errorf("kube-apiserver is not reachable: %w", err)
}

// answered reports whether err is an answer of a working kube-apiserver. A
// 5xx comes from one that cannot serve (or from a proxy in front of it), and
// 408 and 429 from one that did not process the request.
func answered(err error) bool {
	var status apierrors.APIStatus
	if !errors.As(err, &status) {
		return false
	}
	code := status.Status().Code
	return code >= 400 && code < 500 && code != http.StatusRequestTimeout && code != http.StatusTooManyRequests
}

// inconclusiveAttempt is an attempt of a generation that was rolled back
// without a verdict on the generation.
type inconclusiveAttempt struct {
	uid        types.UID
	generation int64
	message    string
}

// keepInconclusive keeps the report of an inconclusive attempt of sc's
// generation: kube-apiserver was unreachable a moment ago, so writing it can
// fail.
func (s *Switchlet) keepInconclusive(sc *api.SwitchConfig, message string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.inconclusive = &inconclusiveAttempt{uid: sc.UID, generation: sc.Generation, message: message}
}

// reportInconclusive writes a kept report of sc's generation to status. It
// returns false if that failed; the report is then kept, and the generation
// is not applied, because its confirmation needs the same write.
func (s *Switchlet) reportInconclusive(ctx context.Context, sc *api.SwitchConfig, st *api.SwitchConfigStatus, notApplied func(reason, message string)) bool {
	s.mu.Lock()
	a := s.inconclusive
	s.mu.Unlock()
	if a == nil {
		return true
	}
	if a.uid == sc.UID && a.generation == sc.Generation {
		notApplied(ReasonInconclusive, a.message+"; it is tried again once kube-apiserver answers")
		if s.write(ctx, sc, st, 0) != 0 {
			return false
		}
		// Later writes of this pass compare with what was written now.
		sc.Status = *st.DeepCopy()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.inconclusive == a {
		s.inconclusive = nil
	}
	return true
}
