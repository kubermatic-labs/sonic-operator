// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"time"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// A per-switch pause (Switch spec.paused) holds every new write the manager
// would make for the switch: the compiler writes no SwitchConfig generation, and
// no SwitchArtifact is released. Each writer checks the pause itself, without the
// cache, right before its write, so that the hold is reported with reason
// SwitchPaused and a message naming the field to clear.
const (
	reasonSwitchPaused = api.SwitchReasonPaused
	// switchPausedRetry is how often a held write checks the pause again.
	// A change of spec.paused also triggers the Switch's reconcilers that
	// watch it.
	switchPausedRetry = 30 * time.Second
)

// pausedError is the refusal of a write for a Switch with spec.paused set.
// Nothing was written.
type pausedError struct {
	// message names the Switch, the field to clear and what still happens.
	message string
}

func (e *pausedError) Error() string { return e.message }

// pauseMessage explains the pause of s: what it holds, what still happens
// and how to end it. It is the message of every hold the pause causes.
func pauseMessage(s *api.Switch) string {
	why := ""
	if s.Spec.PauseReason != "" {
		why = fmt.Sprintf(" (pauseReason: %q)", s.Spec.PauseReason)
	}
	return fmt.Sprintf("Switch %s is paused by spec.paused%s: the manager starts no new write to it. "+
		"What was written or released before the pause is still applied and confirmed, or rolled back, by the switch itself. "+
		"To resume, set spec.paused of Switch %s to false: kubectl patch switch %s --type merge -p '{\"spec\":{\"paused\":false}}'",
		s.Name, why, s.Name, s.Name)
}

// paused returns the refusal for a write for s, or nil when s is not paused.
func paused(s *api.Switch) error {
	if !s.Spec.Paused {
		return nil
	}
	return &pausedError{message: pauseMessage(s)}
}

// switchPaused returns the message of a refusal caused by the switch's
// pause, and whether err is one.
func switchPaused(err error) (string, bool) {
	var held *pausedError
	if !errors.As(err, &held) {
		return "", false
	}
	return truncateMessage(held.message), true
}

// pausedNow reads the Switch name with reader and returns its refusal (a
// *pausedError), nil when it is not paused or does not exist (a deleted Switch
// holds nothing), or the read error: a writer that cannot tell writes nothing.
func pausedNow(ctx context.Context, reader client.Reader, name string) error {
	sw := &api.Switch{}
	if err := reader.Get(ctx, client.ObjectKey{Name: name}, sw); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("read Switch %s to check spec.paused; nothing was written: %w", name, err)
	}
	return paused(sw)
}

// setPausedCondition reports spec.paused in the Switch's Paused condition.
// A Switch that was never paused gets no condition.
func setPausedCondition(s *api.Switch) {
	if !s.Spec.Paused {
		if meta.FindStatusCondition(s.Status.Conditions, api.SwitchConditionPaused) != nil {
			meta.SetStatusCondition(&s.Status.Conditions, metav1.Condition{
				Type: api.SwitchConditionPaused, Status: metav1.ConditionFalse, Reason: api.SwitchReasonNotPaused, ObservedGeneration: s.Generation,
				Message: "spec.paused is not set: changes are written to the SwitchConfig",
			})
		}
		return
	}
	message := pauseMessage(s)
	message += ". The compiler writes no new SwitchConfig generation for it, but a generation written before the pause, " +
		"and SwitchCommand requests such as Reboot, are executed by the switch itself and are not held by the manager"
	meta.SetStatusCondition(&s.Status.Conditions, metav1.Condition{
		Type: api.SwitchConditionPaused, Status: metav1.ConditionTrue, Reason: api.SwitchReasonPaused, ObservedGeneration: s.Generation,
		Message: truncateMessage(message),
	})
}
