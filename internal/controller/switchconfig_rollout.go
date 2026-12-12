// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// compiledReasonRolloutPending is the Compiled reason on a Switch whose
// newer revision waits for its rollout batch.
const compiledReasonRolloutPending = "RolloutPending"

// rolloutDecision returns the staged Fabric of the switch, or "", and the
// revision the compiler must hold back, or "". Without StagedRollout both
// are always empty. The first SwitchConfig of a switch has no previous
// revision to keep, so only changes are staged. Whether a change is staged
// and released is read without the cache, so that a release the rollout has
// since withdrawn (an abort) is never acted on.
func (r *SwitchConfigReconciler) rolloutDecision(ctx context.Context, sw *api.Switch, current *api.SwitchConfig, exists bool, desired *api.SwitchConfig) (string, string, error) {
	if !r.StagedRollout {
		return "", "", nil
	}
	name := sw.Labels[api.FabricLabel]
	if name == "" {
		return "", "", nil
	}
	reader := r.reader()
	changed := exists && !specEqual(&current.Spec, &desired.Spec)
	if !changed {
		reader = r.Client
	}
	fabric := &api.Fabric{}
	if err := reader.Get(ctx, client.ObjectKey{Name: name}, fabric); err != nil {
		if apierrors.IsNotFound(err) {
			return "", "", nil
		}
		return "", "", fmt.Errorf("get Fabric %s: %w", name, err)
	}
	// A Fabric without a rollout releases everything, as no Fabric does.
	if fabric.Spec.Rollout == nil || !fabric.DeletionTimestamp.IsZero() {
		return "", "", nil
	}
	if !changed {
		return name, "", nil
	}
	revision := switchConfigRevision(&desired.Spec)
	if st := fabric.Status.Rollout; st != nil && containsRelease(st.Batch, sw.Name, revision) {
		return name, "", nil
	}
	return name, revision, nil
}

// holdBack keeps the switch's current SwitchConfig and Secret, sends nothing
// to the switch, and reports the held revision. The delivery is skipped as
// well: it stages the current source objects, which already carry the held
// change.
func (r *SwitchConfigReconciler) holdBack(ctx context.Context, sw *api.Switch, sources []compileSource, result compileResult, fabric, revision string, current *api.SwitchConfig) (ctrl.Result, error) {
	pending := &api.PendingSwitchConfig{Revision: revision, Fabric: fabric, Since: metav1.Now()}
	if p := sw.Status.PendingSwitchConfig; p != nil && p.Revision == revision && p.Fabric == fabric {
		pending.Since = p.Since
	}
	held := rolloutSummary(fabric, revision)
	errs := []error{
		r.setSwitchRollout(ctx, sw, fabric, switchConfigRevision(&current.Spec), pending),
		r.setSwitchCompiled(ctx, sw, metav1.ConditionTrue, compiledReasonRolloutPending,
			fmt.Sprintf("The %s; SwitchConfig %s/%s keeps generation %d", held, current.Namespace, current.Name, current.Generation)),
	}
	for _, s := range sources {
		outcome, ok := result.Outcomes[sourceID(s.Kind, s.Obj.GetName())]
		if !ok {
			continue
		}
		if outcome.Compiled {
			outcome.Message = fmt.Sprintf("%s; the switch's %s", outcome.Message, held)
		}
		// Applied keeps describing the SwitchConfig the switch has.
		errs = append(errs, r.setSourceConditions(ctx, s.Obj, compiledCondition(outcome), nil))
	}
	return ctrl.Result{RequeueAfter: resyncAfter(result)}, errors.Join(errs...)
}

// setSwitchRollout records the revision of the switch's SwitchConfig and the
// held revision, if any, on the Switch. Outside a staged Fabric it clears
// both.
func (r *SwitchConfigReconciler) setSwitchRollout(ctx context.Context, sw *api.Switch, fabric, revision string, pending *api.PendingSwitchConfig) error {
	if fabric == "" {
		revision, pending = "", nil
	}
	if sw.Status.SwitchConfigRevision == revision && reflect.DeepEqual(sw.Status.PendingSwitchConfig, pending) {
		return nil
	}
	original := sw.DeepCopy()
	sw.Status.SwitchConfigRevision, sw.Status.PendingSwitchConfig = revision, pending
	if err := r.Status().Patch(ctx, sw, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{})); err != nil {
		return fmt.Errorf("update Switch rollout status: %w", err)
	}
	return nil
}

// enqueueFabricSwitches maps Fabric events to the switches the compiler
// must revisit: every member when the Fabric appears, disappears or its spec
// changes, and the members of the released batch otherwise.
func (r *SwitchConfigReconciler) enqueueFabricSwitches() handler.EventHandler {
	members := func(ctx context.Context, fabric string, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
		list := &api.SwitchList{}
		if err := r.List(ctx, list, client.MatchingLabels{api.FabricLabel: fabric}); err != nil {
			return
		}
		for _, sw := range list.Items {
			q.Add(reconcile.Request{NamespacedName: client.ObjectKey{Name: sw.Name}})
		}
	}
	batch := func(obj client.Object, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
		f, ok := obj.(*api.Fabric)
		if !ok || f.Status.Rollout == nil {
			return
		}
		for _, rel := range f.Status.Rollout.Batch {
			q.Add(reconcile.Request{NamespacedName: client.ObjectKey{Name: rel.Switch}})
		}
	}
	return handler.Funcs{
		CreateFunc: func(ctx context.Context, e event.CreateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			members(ctx, e.Object.GetName(), q)
		},
		DeleteFunc: func(ctx context.Context, e event.DeleteEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			members(ctx, e.Object.GetName(), q)
		},
		UpdateFunc: func(ctx context.Context, e event.UpdateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			if e.ObjectOld.GetGeneration() != e.ObjectNew.GetGeneration() || !slices.Equal(e.ObjectOld.GetFinalizers(), e.ObjectNew.GetFinalizers()) ||
				!e.ObjectOld.GetDeletionTimestamp().Equal(e.ObjectNew.GetDeletionTimestamp()) {
				members(ctx, e.ObjectNew.GetName(), q)
				return
			}
			batch(e.ObjectNew, q)
		},
	}
}
