// SPDX-License-Identifier: Apache-2.0
package controller

import (
	"context"
	"errors"
	"fmt"
	"sync"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// ArtifactReconciler releases the switchlet versions declared in
// SwitchArtifacts. It never reaches a switch: see artifact_switchlet.go.
type ArtifactReconciler struct {
	client.Client
	APIReader   client.Reader
	ObserveOnly bool
	// AllowSwitchletUpgrades releases SwitchArtifacts.
	AllowSwitchletUpgrades bool
	// MaxConcurrentReconciles bounds parallel SwitchArtifacts.
	// controller-runtime never reconciles the same object concurrently.
	MaxConcurrentReconciles int
}

// +kubebuilder:rbac:groups=sonic.k8c.io,resources=switchartifacts,verbs=get;list;watch
// +kubebuilder:rbac:groups=sonic.k8c.io,resources=switchartifacts/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=sonic.k8c.io,resources=switches;switchmlags;switchartifactrollouts,verbs=get;list;watch

// artifactReasonWaitingForGroup is the reason of the conditions of a
// SwitchArtifact whose staging waits for another member of its spine or MLAG
// group. It also tells the gate of the other members that this one is not
// changing its switch (see artifactGroupWait).
const artifactReasonWaitingForGroup = "WaitingForGroup"

// artifactStagingGate serializes the gate checks of the workers of this
// manager, and guards artifactMarked.
var artifactStagingGate sync.Mutex

// artifactMarked holds the SwitchArtifacts whose WaitingForGroup marker this
// process wrote, and that have not passed the gate since. It is keyed by
// namespace and name, which is all a pass knows of a SwitchArtifact that is
// gone; the value is the UID, so that an entry never counts for another
// object of the same name.
//
// The tie-break yields only to these: a stored marker this process did not
// write may be stale (another worker, or a process that stopped between a
// stage call and its status write, may have staged since), so it counts as
// changing. After a restart nothing is yielded to until markers are written
// again; by then a SwitchArtifact whose candidate is in flight observed it
// and wrote a status that is not waiting. Two that wait for each other both
// write markers, and the one first in namespace/name order goes first.
var artifactMarked = map[types.NamespacedName]types.UID{}

// dropArtifactMarker forgets the marker of a SwitchArtifact that is deleted.
// Without an entry nothing yields to it, so this never lets a second member
// of a group stage.
func dropArtifactMarker(key types.NamespacedName) {
	artifactStagingGate.Lock()
	defer artifactStagingGate.Unlock()
	delete(artifactMarked, key)
}

// artifactGroupWait is the error of a SwitchArtifact whose staging waits for
// another member of its group.
type artifactGroupWait struct{ why string }

func (e *artifactGroupWait) Error() string { return e.why }

func (r *ArtifactReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).For(&api.SwitchArtifact{}).
		WithOptions(controller.Options{MaxConcurrentReconciles: max(r.MaxConcurrentReconciles, 1)}).
		Complete(r)
}

func (r *ArtifactReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	if r.APIReader == nil {
		return ctrl.Result{}, fmt.Errorf("artifacts require uncached API reader")
	}
	obj := &api.SwitchArtifact{}
	if err := r.APIReader.Get(ctx, req.NamespacedName, obj); err != nil {
		if apierrors.IsNotFound(err) {
			dropArtifactMarker(req.NamespacedName)
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if obj.Spec.Switchlet == nil {
		return ctrl.Result{}, r.refusePushArtifact(ctx, obj)
	}
	result, err := r.reconcileSwitchlet(ctx, obj)
	if errors.Is(err, errArtifactChanged) {
		return ctrl.Result{Requeue: true}, nil
	}
	return result, err
}

// refusePushArtifact reports a SwitchArtifact that an earlier release stored
// with files for push delivery. Nothing acts on it, and it holds back no other
// switch.
func (r *ArtifactReconciler) refusePushArtifact(ctx context.Context, obj *api.SwitchArtifact) error {
	original := obj.DeepCopy()
	obj.Status.ObservedGeneration = obj.Generation
	obj.Status.ConfigurationVerified, obj.Status.RuntimeVerified, obj.Status.PersistenceVerified = false, false, false
	message := "This SwitchArtifact declares files for push delivery, which was removed: it has no effect any more. The files stay on the switch as they are; they change only with a new installation of the switch. Delete this object"
	for _, t := range []string{"Ready", "ConfigurationReady", "RuntimeReady", "PersistenceReady", "RecoveryReady"} {
		meta.SetStatusCondition(&obj.Status.Conditions, metav1.Condition{Type: t, Status: metav1.ConditionFalse, Reason: reasonPushRemoved, Message: message, ObservedGeneration: obj.Generation})
	}
	if equality.Semantic.DeepEqual(original, obj) {
		return nil
	}
	log.FromContext(ctx).Error(nil, message, "switchArtifact", client.ObjectKeyFromObject(obj), "switch", obj.Spec.SwitchName)
	return client.IgnoreNotFound(r.Status().Patch(ctx, obj, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{})))
}

func (r *ArtifactReconciler) checkArtifactClaims(ctx context.Context, obj *api.SwitchArtifact) error {
	claims := &api.SwitchArtifactList{}
	if err := r.APIReader.List(ctx, claims); err != nil {
		return fmt.Errorf("artifact ownership unavailable")
	}
	for _, other := range claims.Items {
		if other.UID != obj.UID && other.Spec.Switchlet != nil && other.Spec.SwitchName == obj.Spec.SwitchName && other.Spec.ManagementPolicy == "Manage" {
			return fmt.Errorf("conflicting artifact bundle owner")
		}
	}
	return nil
}

// checkArtifactGroup applies the spine and MLAG gate of the
// SwitchArtifactRollout to staging, for every SwitchArtifact, hand-written or
// not: the SwitchArtifact waits while a SwitchArtifact of another member of
// its groups may be changing its switch. Two that wait for each other at the
// same time go in "namespace/name" order: one that waits records it
// (artifactReasonWaitingForGroup), and a SwitchArtifact with a lower key
// does not wait for it.
func (r *ArtifactReconciler) checkArtifactGroup(ctx context.Context, obj *api.SwitchArtifact) error {
	groups, err := readArtifactGroups(ctx, r.APIReader, nil)
	if err != nil {
		return fmt.Errorf("artifact spine and MLAG groups unavailable")
	}
	key := obj.Namespace + "/" + obj.Name
	// Called with artifactStagingGate held.
	yield := func(a *api.SwitchArtifact) bool {
		return artifactWaitingForGroup(a) && key < a.Namespace+"/"+a.Name && a.UID != "" && artifactMarked[client.ObjectKeyFromObject(a)] == a.UID
	}
	if why := groups.waitFor(obj.Spec.SwitchName, nil, yield); why != "" {
		return &artifactGroupWait{why: "staging " + why}
	}
	return nil
}

// enterStaging runs the gate. Whatever the outcome, no other SwitchArtifact
// yields to this one until it writes a new marker: when the gate passes it
// is about to change its switch, and when it fails its marker is written at
// the end of the pass, if the status write succeeds.
func (r *ArtifactReconciler) enterStaging(ctx context.Context, obj *api.SwitchArtifact) error {
	artifactStagingGate.Lock()
	defer artifactStagingGate.Unlock()
	delete(artifactMarked, client.ObjectKeyFromObject(obj))
	return r.checkArtifactGroup(ctx, obj)
}

// artifactWaitingForGroup is true when the artifact controller held the
// SwitchArtifact's current generation back at the gate, which it does only
// while the switch is not changing for it.
func artifactWaitingForGroup(a *api.SwitchArtifact) bool {
	c := meta.FindStatusCondition(a.Status.Conditions, "Ready")
	return c != nil && c.Reason == artifactReasonWaitingForGroup && c.ObservedGeneration == a.Generation && a.Status.ObservedGeneration == a.Generation
}
