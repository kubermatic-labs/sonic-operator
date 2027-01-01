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
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

// A SwitchArtifact with spec.switchlet: the manager never reaches the switch.
// It decides when a declared release may start (status.releasedGeneration)
// and turns what the switch reports (status.switchlet) into conditions. The
// switch does the rest: internal/switchlet/upgrade.go.
//
// A release that the switch has not taken up can be withdrawn; the switch
// takes it up with a status write that names the resourceVersion it read, so
// one of the two writes loses. From then on only the switch says when it is
// settled, and the finalizer keeps the object until then.
//
// spec.watchdog needs no state of its own here: while the switch replaces its
// rollback watchdog, status.switchlet says Preparing for the generation, and when
// that fails it says RolledBack.

// +kubebuilder:rbac:groups=sonic.k8c.io,resources=switchartifacts,verbs=patch
// +kubebuilder:rbac:groups=sonic.k8c.io,resources=switchconfigs,verbs=get

const (
	artifactPoll = 15 * time.Second
	// artifactSettleTime is the time after which a switch that does not
	// report has finished whatever it started before the deletion: a download
	// started before does not lead to an installation, and the supervisor
	// ends an update without help within minutes.
	artifactSettleTime = 30 * time.Minute

	artifactReasonWaitingForSwitch = "WaitingForSwitch"
	artifactReasonDeleting         = "WaitingForSwitchToSettle"
)

// reconcileSwitchlet handles a SwitchArtifact with spec.switchlet.
func (r *ArtifactReconciler) reconcileSwitchlet(ctx context.Context, obj *api.SwitchArtifact) (ctrl.Result, error) {
	if !obj.DeletionTimestamp.IsZero() {
		dropArtifactMarker(client.ObjectKeyFromObject(obj))
		return r.finishSwitchlet(ctx, obj)
	}
	original := obj.DeepCopy()
	gen, st := obj.Generation, &obj.Status
	st.ObservedGeneration = gen
	st.ConfigurationVerified, st.RuntimeVerified, st.PersistenceVerified = false, false, false
	st.RecoveryPhase, st.RecoveryReason, st.Identity = "Unknown", "", obj.Spec.Switchlet.SHA256

	reason, message := "", ""
	requeue := artifactPoll
	waiting := false
	report := st.Switchlet
	taken := st.ReleasedGeneration > 0 && report != nil && report.Generation == st.ReleasedGeneration
	switch {
	case taken && st.ReleasedGeneration == gen && (report.Final || !report.Settled()):
		reason, message = switchletOutcome(obj)
	case taken && !report.Settled():
		reason, message = artifactReasonWaitingForSwitch, fmt.Sprintf("generation %d is still in flight on the switch (%s)", report.Generation, report.Phase)
	default:
		// Also before another attempt of a release that was rolled back
		// without a verdict.
		held, err := r.releaseSwitchlet(ctx, obj)
		if err != nil {
			return ctrl.Result{}, err
		}
		if held == nil {
			st.ReleasedGeneration = gen
			reason, message = artifactReasonWaitingForSwitch, "released; the switch has not taken it up yet"
			if taken {
				reason, message = switchletOutcome(obj)
			}
			break
		}
		st.ReleasedGeneration = 0
		var group *artifactGroupWait
		if paused, ok := switchPaused(held); ok {
			reason, message, requeue = reasonSwitchPaused, paused, switchPausedRetry
		} else if errors.As(held, &group) {
			reason, message, waiting = artifactReasonWaitingForGroup, group.why, true
		} else {
			reason, message = "Blocked", held.Error()
		}
	}
	ready := reason == ""
	if ready {
		reason, message = "Verified", "the switch runs the declared switchlet"
	}
	for _, c := range []struct {
		name string
		ok   bool
	}{{"Ready", ready}, {"ConfigurationReady", st.ConfigurationVerified}, {"RuntimeReady", st.RuntimeVerified}, {"PersistenceReady", st.PersistenceVerified}, {"RecoveryReady", st.RecoveryPhase == api.ArtifactPhaseConfirmed}} {
		cond := metav1.Condition{Type: c.name, Status: metav1.ConditionFalse, Reason: reason, Message: truncateMessage(message), ObservedGeneration: gen}
		if c.ok {
			cond.Status, cond.Reason = metav1.ConditionTrue, "Verified"
		}
		meta.SetStatusCondition(&st.Conditions, cond)
	}
	// The optimistic lock is what makes withdrawing a release safe.
	if err := r.Status().Patch(ctx, obj, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{})); err != nil {
		if apierrors.IsConflict(err) {
			return ctrl.Result{Requeue: true}, nil
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	artifactStagingGate.Lock()
	defer artifactStagingGate.Unlock()
	if waiting {
		artifactMarked[client.ObjectKeyFromObject(obj)] = obj.UID
	} else {
		delete(artifactMarked, client.ObjectKeyFromObject(obj))
	}
	return ctrl.Result{RequeueAfter: requeue}, nil
}

// switchletOutcome puts the switch's report about the current generation
// into the status. It returns why the release is not running, or "".
func switchletOutcome(obj *api.SwitchArtifact) (reason, message string) {
	st, report := &obj.Status, obj.Status.Switchlet
	st.RecoveryPhase, st.RecoveryReason = report.Phase, report.Reason
	if report.Phase == api.ArtifactPhaseConfirmed {
		st.ConfirmedGeneration = report.Generation
		if report.RunningSHA256 != obj.Spec.Switchlet.SHA256 {
			return "NotRunning", "the switch confirmed this release before and now runs another switchlet, for example because it was reinstalled. A generation is installed once: declare the release again by setting managementPolicy to Observe and back to Manage"
		}
		if want := obj.Spec.Watchdog; want != nil && (st.Watchdog == nil || st.Watchdog.Generation != report.Generation || st.Watchdog.InstalledSHA256 != want.SHA256) {
			return "WatchdogNotInstalled", "the switch confirmed this release before, and another rollback watchdog is installed now, for example because it was reinstalled. A generation is installed once: declare the release again by setting managementPolicy to Observe and back to Manage"
		}
		st.ConfigurationVerified, st.RuntimeVerified, st.PersistenceVerified = true, true, true
		return "", ""
	}
	reason, message = report.Reason, report.Message
	if reason == "" {
		reason = report.Phase
	}
	if message == "" {
		message = "the switch reports phase " + report.Phase
	}
	if report.Settled() && report.Final && report.Phase != api.ArtifactSwitchletWithdrawn {
		// Nothing of this generation runs or will run.
		st.RolledBackGeneration = report.Generation
		message += "; declare another release"
	}
	return reason, message
}

// releaseSwitchlet checks whether the current generation may start now. held
// says why not.
func (r *ArtifactReconciler) releaseSwitchlet(ctx context.Context, obj *api.SwitchArtifact) (held, err error) {
	switch {
	case r.ObserveOnly:
		return errors.New("the manager runs with --observe-only"), nil
	case !r.AllowSwitchletUpgrades:
		return errors.New("the manager runs without --allow-switchlet-upgrades"), nil
	case obj.Spec.Watchdog != nil && !r.AllowWatchdogUpgrades:
		return errors.New("spec.watchdog is set, and the manager runs without --allow-watchdog-upgrades"), nil
	case obj.Spec.ManagementPolicy != "Manage":
		return errors.New("spec.managementPolicy is not Manage"), nil
	case obj.Namespace != api.SwitchConfigNamespace || obj.Name != obj.Spec.SwitchName:
		return fmt.Errorf("a switch reads only the SwitchArtifact %s/%s", api.SwitchConfigNamespace, obj.Spec.SwitchName), nil
	}
	sw := &api.Switch{}
	if err := r.APIReader.Get(ctx, client.ObjectKey{Name: obj.Spec.SwitchName}, sw); err != nil {
		if apierrors.IsNotFound(err) {
			return fmt.Errorf("the Switch %s does not exist", obj.Spec.SwitchName), nil
		}
		return nil, err
	}
	if !sw.DeletionTimestamp.IsZero() {
		return fmt.Errorf("the Switch %s is being deleted", sw.Name), nil
	}
	if !meta.IsStatusConditionTrue(sw.Status.Conditions, api.SwitchConditionSwitchletConnected) {
		return errors.New("the switchlet is not connected"), nil
	}
	capable, err := r.switchCapable(ctx, sw, api.SwitchConfigCapabilitySwitchletUpgrade)
	if err != nil {
		return nil, err
	}
	if !capable {
		return errors.New("the switch does not accept releases: its ZTP run installed no artifact supervisor. Start the manager with --supervisor-artifact-url and --supervisor-artifact-digest and run ZTP on the switch again"), nil
	}
	if obj.Spec.Watchdog != nil {
		// A switchlet without the capability would skip the watchdog.
		if capable, err = r.switchCapable(ctx, sw, api.SwitchConfigCapabilityWatchdogUpgrade); err != nil {
			return nil, err
		}
		if !capable {
			return errors.New("the switch cannot replace its rollback watchdog: its switchlet or its artifact supervisor is too old. Upgrade the switchlet without spec.watchdog first; a newer supervisor needs a ZTP run"), nil
		}
	}
	if err := r.checkArtifactClaims(ctx, obj); err != nil {
		return err, nil
	}
	if err := pausedNow(ctx, r.APIReader, sw.Name); err != nil {
		if _, paused := switchPaused(err); paused {
			return err, nil
		}
		return nil, err
	}
	// Before the gate: this write must not come between it and the release.
	if !controllerutil.ContainsFinalizer(obj, api.SwitchArtifactFinalizer) {
		return nil, r.setSwitchletFinalizer(ctx, obj, true)
	}
	if err := r.enterStaging(ctx, obj); err != nil {
		var group *artifactGroupWait
		if errors.As(err, &group) {
			return err, nil
		}
		return nil, err
	}
	return nil, nil
}

// errArtifactChanged ends a pass whose metadata write changed the object; the
// next pass starts from it.
var errArtifactChanged = errors.New("SwitchArtifact finalizer written; reconciling again")

func (r *ArtifactReconciler) setSwitchletFinalizer(ctx context.Context, obj *api.SwitchArtifact, want bool) error {
	base := obj.DeepCopy()
	next := obj.DeepCopy()
	if want {
		controllerutil.AddFinalizer(next, api.SwitchArtifactFinalizer)
	} else {
		controllerutil.RemoveFinalizer(next, api.SwitchArtifactFinalizer)
	}
	if err := r.Patch(ctx, next, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
		return err
	}
	return errArtifactChanged
}

func (r *ArtifactReconciler) switchCapable(ctx context.Context, sw *api.Switch, capability string) (bool, error) {
	sc := &api.SwitchConfig{}
	if err := r.APIReader.Get(ctx, client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: sw.ObjectName()}, sc); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	return switchletCapable(sc, capability), nil
}

// finishSwitchlet removes the finalizer of a deleted SwitchArtifact once its
// switch cannot be changing for it any more. Until then the object holds the
// spine and MLAG gate: its new metadata.generation is not observed.
func (r *ArtifactReconciler) finishSwitchlet(ctx context.Context, obj *api.SwitchArtifact) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(obj, api.SwitchArtifactFinalizer) {
		return ctrl.Result{}, nil
	}
	done, err := r.switchletSettled(ctx, obj)
	if err != nil {
		return ctrl.Result{}, err
	}
	if done {
		if err := r.setSwitchletFinalizer(ctx, obj, false); !errors.Is(err, errArtifactChanged) {
			return ctrl.Result{}, client.IgnoreNotFound(err)
		}
		return ctrl.Result{}, nil
	}
	original := obj.DeepCopy()
	meta.SetStatusCondition(&obj.Status.Conditions, metav1.Condition{Type: "Ready", Status: metav1.ConditionFalse, Reason: artifactReasonDeleting, ObservedGeneration: obj.Generation,
		Message: fmt.Sprintf("deleted; kept until the switch reports that release %d is settled, the Switch is deleted, or the switch was not heard of for %s after the deletion", obj.Status.ReleasedGeneration, artifactSettleTime)})
	if err := r.Status().Patch(ctx, obj, client.MergeFrom(original)); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	return ctrl.Result{RequeueAfter: artifactPoll}, nil
}

func (r *ArtifactReconciler) switchletSettled(ctx context.Context, obj *api.SwitchArtifact) (bool, error) {
	st := obj.Status
	if st.ReleasedGeneration == 0 || (st.Switchlet != nil && st.Switchlet.Generation == st.ReleasedGeneration && st.Switchlet.Settled()) {
		return true, nil
	}
	sw := &api.Switch{}
	if err := r.APIReader.Get(ctx, client.ObjectKey{Name: obj.Spec.SwitchName}, sw); err != nil {
		return apierrors.IsNotFound(err), client.IgnoreNotFound(err)
	}
	if !sw.DeletionTimestamp.IsZero() {
		return true, nil
	}
	if time.Since(obj.DeletionTimestamp.Time) < artifactSettleTime {
		return false, nil
	}
	// Late, but it still reports: it settles by itself.
	if meta.IsStatusConditionTrue(sw.Status.Conditions, api.SwitchConditionSwitchletConnected) {
		capable, err := r.switchCapable(ctx, sw, api.SwitchConfigCapabilitySwitchletUpgrade)
		return !capable, err
	}
	return true, nil
}
