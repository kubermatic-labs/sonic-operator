// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
)

// A per-switch pause (Switch spec.paused) holds every new write the manager
// would make for the switch: the compiler writes no SwitchConfig generation, and
// no SwitchArtifact is released. Each writer checks the pause itself, without the
// cache, right before its write, so that the hold is reported with reason
// SwitchPaused and a message naming the field to clear.
//
// The switchlet enforces the pause for what the manager wrote before, and for
// SwitchCommands. The compiler tells it with annotations of the SwitchConfig
// (pauseMark), which are no new generation.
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
		"What the switch already started is still confirmed, or rolled back, by the switch itself. "+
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
// A Switch that was never paused gets no condition. enforcement says what the
// switchlet does about the pause (pauseEnforcement).
func setPausedCondition(s *api.Switch, enforcement string) {
	if !s.Spec.Paused {
		if meta.FindStatusCondition(s.Status.Conditions, api.SwitchConditionPaused) != nil {
			meta.SetStatusCondition(&s.Status.Conditions, metav1.Condition{
				Type: api.SwitchConditionPaused, Status: metav1.ConditionFalse, Reason: api.SwitchReasonNotPaused, ObservedGeneration: s.Generation,
				Message: "spec.paused is not set: changes are written to the SwitchConfig",
			})
		}
		return
	}
	message := pauseMessage(s) + ". " + enforcement
	meta.SetStatusCondition(&s.Status.Conditions, metav1.Condition{
		Type: api.SwitchConditionPaused, Status: metav1.ConditionTrue, Reason: api.SwitchReasonPaused, ObservedGeneration: s.Generation,
		Message: truncateMessage(message),
	})
}

// reportPause sets the Paused condition of s. The SwitchConfig is read only
// while s is paused.
func (r *SwitchReconciler) reportPause(ctx context.Context, s *api.Switch) {
	if !s.Spec.Paused {
		setPausedCondition(s, "")
		return
	}
	sc := &api.SwitchConfig{}
	err := r.Get(ctx, client.ObjectKey{Namespace: r.switchNamespace(), Name: s.ObjectName()}, sc)
	switch {
	case apierrors.IsNotFound(err), err == nil && controlledByOtherSwitch(sc, s):
		setPausedCondition(s, pauseEnforcement(nil))
	case err != nil:
		setPausedCondition(s, "Whether the switch enforces the pause is not known: its SwitchConfig could not be read")
	default:
		setPausedCondition(s, pauseEnforcement(sc))
	}
}

// pauseEnforcementChanged passes the SwitchConfig events that change what
// pauseEnforcement says.
var pauseEnforcementChanged = predicate.Funcs{
	UpdateFunc: func(e event.UpdateEvent) bool {
		before, ok1 := e.ObjectOld.(*api.SwitchConfig)
		after, ok2 := e.ObjectNew.(*api.SwitchConfig)
		return !ok1 || !ok2 || pauseEnforcement(before) != pauseEnforcement(after)
	},
}

// pauseEnforcement says whether the switchlet that reports into sc enforces the
// pause. sc is nil when the switch has no SwitchConfig.
func pauseEnforcement(sc *api.SwitchConfig) string {
	const without = "a generation written before the pause is still applied, and SwitchCommand requests such as Reboot still run"
	switch {
	case sc == nil:
		return "The switch has no SwitchConfig, so there is no generation to apply; its switchlet refuses SwitchCommand requests such as Reboot if it supports the pause"
	case !api.SwitchConfigPaused(sc):
		return "Its SwitchConfig does not carry the pause yet; until then " + without
	case sc.Status.Driver == nil:
		return "Whether the switch enforces the pause is not known: its switchlet has not reported to its SwitchConfig yet"
	case api.SwitchletEnforcesPause(sc):
		return "The switchlet enforces the pause: it starts no generation written before the pause, and refuses SwitchCommand requests that change the switch, such as Reboot"
	}
	version := "unknown"
	if d := sc.Status.Driver; d != nil && d.Version != "" {
		version = d.Version
	}
	return fmt.Sprintf("NOT enforced by the switch: its switchlet (version %s) does not report the capability %s, so %s. Upgrade the switchlet",
		version, api.SwitchConfigCapabilityPause, without)
}

// pauseMark is what a SwitchConfig says about the pause of its switch.
type pauseMark struct {
	paused bool
	reason string
}

func pauseMarkOf(sc *api.SwitchConfig) pauseMark {
	return pauseMark{paused: api.SwitchConfigPaused(sc), reason: sc.Annotations[api.SwitchConfigAnnotationPauseReason]}
}

func pauseMarkFor(sw *api.Switch) pauseMark {
	if !sw.Spec.Paused {
		return pauseMark{}
	}
	return pauseMark{paused: true, reason: sw.Spec.PauseReason}
}

// annotate makes sc say m.
func (m pauseMark) annotate(sc *api.SwitchConfig) {
	set := func(key, value string) {
		if value == "" {
			delete(sc.Annotations, key)
			return
		}
		if sc.Annotations == nil {
			sc.Annotations = map[string]string{}
		}
		sc.Annotations[key] = value
	}
	paused := ""
	if m.paused {
		paused = "true"
	}
	set(api.SwitchConfigAnnotationPaused, paused)
	set(api.SwitchConfigAnnotationPauseReason, m.reason)
}

// carryPause returns what the SwitchConfig of sw is to say about the pause,
// and writes it if the switch is paused and current does not say so. Only the
// annotations are written, so current keeps its generation and nothing that the
// pause holds back reaches the switch with it.
//
// A resume is not written here: the switchlet would start the generation it
// held, and the newest one after it. It goes with the write of the newest
// generation (writeSwitchConfig), or, when there is nothing to write, with
// resumeWithoutWrite.
//
// The cache may serve an older Switch than the one that current was marked
// for, so a difference is judged on an uncached read.
func (r *SwitchConfigReconciler) carryPause(ctx context.Context, sw *api.Switch, current *api.SwitchConfig, exists bool) (pauseMark, error) {
	want := pauseMarkFor(sw)
	if !exists || want == pauseMarkOf(current) {
		return want, nil
	}
	want, err := r.livePauseMark(ctx, sw)
	if err != nil || !want.paused {
		return want, err
	}
	return want, r.markPause(ctx, current, want)
}

// livePauseMark is pauseMarkFor(sw) as kube-apiserver has sw now.
func (r *SwitchConfigReconciler) livePauseMark(ctx context.Context, sw *api.Switch) (pauseMark, error) {
	live := &api.Switch{}
	if err := r.reader().Get(ctx, client.ObjectKey{Name: sw.Name}, live); err != nil {
		return pauseMark{}, fmt.Errorf("read Switch %s to carry spec.paused to its SwitchConfig: %w", sw.Name, err)
	}
	return pauseMarkFor(live), nil
}

// markPause writes want to the annotations of current, and nothing else. It
// then holds the SwitchConfig as kube-apiserver has it.
func (r *SwitchConfigReconciler) markPause(ctx context.Context, current *api.SwitchConfig, want pauseMark) error {
	if want == pauseMarkOf(current) {
		return nil
	}
	said := &api.SwitchConfig{}
	want.annotate(said)
	annotations := map[string]any{api.SwitchConfigAnnotationPaused: nil, api.SwitchConfigAnnotationPauseReason: nil}
	for key, value := range said.Annotations {
		annotations[key] = value
	}
	// Without a resourceVersion: the patch names only the two annotations, and
	// a pause must not lose to the status writes of the switchlet. The UID
	// keeps it off another SwitchConfig of the same name.
	body, err := json.Marshal(map[string]any{"metadata": map[string]any{"uid": current.UID, "annotations": annotations}})
	if err != nil {
		return err
	}
	marked := &api.SwitchConfig{ObjectMeta: metav1.ObjectMeta{Namespace: current.Namespace, Name: current.Name}}
	if err := r.Patch(ctx, marked, client.RawPatch(types.MergePatchType, body)); err != nil {
		return fmt.Errorf("carry spec.paused to SwitchConfig %s/%s: %w", current.Namespace, current.Name, err)
	}
	*current = *marked
	return nil
}

// resumeWithoutWrite takes the pause off current in a pass that keeps its spec
// although sw is not paused: the staged rollout holds the change, or the
// compiler cannot write it. The switch then applies what it has.
func (r *SwitchConfigReconciler) resumeWithoutWrite(ctx context.Context, sw *api.Switch, current *api.SwitchConfig) error {
	if current.ResourceVersion == "" || !pauseMarkOf(current).paused {
		return nil
	}
	if err := pausedNow(ctx, r.reader(), sw.Name); err != nil {
		if _, paused := switchPaused(err); paused {
			return nil
		}
		return err
	}
	return r.markPause(ctx, current, pauseMark{})
}
