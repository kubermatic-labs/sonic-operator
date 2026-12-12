// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"time"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// switchConfigRevision identifies a SwitchConfig spec. The compiler output is
// deterministic, so the same input always has the same revision.
func switchConfigRevision(spec *api.SwitchConfigSpec) string {
	data, err := json.Marshal(spec)
	if err != nil {
		// A spec that cannot be encoded is never written either.
		return ""
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])[:16]
}

// switchConfigHealthy reports whether the switch applied the SwitchConfig's
// current generation and reports Configured, Running and Persisted for it.
func switchConfigHealthy(sc *api.SwitchConfig) bool {
	if sc.Generation <= 0 || sc.Status.AppliedGeneration != sc.Generation {
		return false
	}
	for _, t := range []string{api.SwitchConfigConditionConfigured, api.SwitchConfigConditionRunning, api.SwitchConfigConditionPersisted} {
		c := meta.FindStatusCondition(sc.Status.Conditions, t)
		if c == nil || c.Status != metav1.ConditionTrue || c.ObservedGeneration != sc.Generation {
			return false
		}
	}
	return true
}

// switchConfigFailed reports whether the switch rolled back the current
// generation.
func switchConfigFailed(sc *api.SwitchConfig) bool {
	return sc.Generation > 0 && sc.Status.FailedGeneration == sc.Generation
}

// pendingRevision is the revision the compiler holds for a switch of this
// fabric, or "".
func pendingRevision(sw *api.Switch, fabric string) string {
	if p := sw.Status.PendingSwitchConfig; p != nil && p.Fabric == fabric {
		return p.Revision
	}
	return ""
}

type memberState int

const (
	memberWaiting memberState = iota
	memberDone
	memberFailed
	memberSuperseded
)

// releaseState evaluates one released switch. The compiler writes the
// SwitchConfig before it records the revision on the Switch, and the cache
// of each object only moves forward, so a revision recorded on the Switch
// whose SwitchConfig is not yet in the cache is waited for, never mistaken
// for a superseded one.
func releaseState(sw *api.Switch, sc *api.SwitchConfig, revision, fabric string) memberState {
	switch {
	case sw.Status.SwitchConfigRevision == revision:
		if sc == nil || switchConfigRevision(&sc.Spec) != revision {
			return memberWaiting
		}
		if switchConfigFailed(sc) {
			return memberFailed
		}
		if switchConfigHealthy(sc) {
			return memberDone
		}
		return memberWaiting
	case pendingRevision(sw, fabric) == revision:
		return memberWaiting
	default:
		return memberSuperseded
	}
}

// rolloutInput is everything one rollout step reads.
type rolloutInput struct {
	fabric  string
	spec    *api.FabricRollout
	members map[string]*api.Switch
	configs map[string]*api.SwitchConfig
	peers   map[string][]string
	now     time.Time
}

func (in *rolloutInput) batchSize() int {
	if in.spec.BatchSize < 1 {
		return 1
	}
	return int(in.spec.BatchSize)
}

func (in *rolloutInput) pauseOnFailure() bool {
	return in.spec.PauseOnFailure == nil || *in.spec.PauseOnFailure
}

func (in *rolloutInput) deadline() time.Duration {
	if in.spec.ProgressDeadlineSeconds < 1 {
		return 10 * time.Minute
	}
	return time.Duration(in.spec.ProgressDeadlineSeconds) * time.Second
}

func containsRelease(list []api.FabricRolloutRelease, sw, revision string) bool {
	return slices.Contains(list, api.FabricRolloutRelease{Switch: sw, Revision: revision})
}

func addRelease(list []api.FabricRolloutRelease, r api.FabricRolloutRelease) []api.FabricRolloutRelease {
	if slices.Contains(list, r) {
		return list
	}
	return append(list, r)
}

func releaseNames(list []api.FabricRolloutRelease) []string {
	names := make([]string, 0, len(list))
	for _, r := range list {
		names = append(names, r.Switch)
	}
	return names
}

func stickyPause(st *api.FabricRolloutStatus) bool {
	return st.Phase == api.FabricRolloutPaused && (st.Reason == api.FabricRolloutReasonFailed || st.Reason == api.FabricRolloutReasonDeadlineExceeded)
}

// stepRollout advances a rollout by one step. It is a function of the
// previous status and the API objects only, so a restarted manager
// continues where the previous one stopped. It returns the new status and
// when the step must run again even without an event.
func stepRollout(in rolloutInput, prev *api.FabricRolloutStatus) (*api.FabricRolloutStatus, time.Duration) {
	st := &api.FabricRolloutStatus{}
	if prev != nil {
		st = prev.DeepCopy()
	}
	names := make([]string, 0, len(in.members))
	for name := range in.members {
		names = append(names, name)
	}
	sort.Strings(names)

	in.prune(st)
	in.operatorActions(st, names)
	waiting, failedNow := in.evaluateBatch(st)
	if len(failedNow) > 0 && in.pauseOnFailure() && !stickyPause(st) {
		st.Phase, st.Reason = api.FabricRolloutPaused, api.FabricRolloutReasonFailed
		st.Message = fmt.Sprintf("Batch %d: %s rolled back the new revision; resume the rollout to continue", st.BatchNumber, summarizeIDs(failedNow))
	}
	var requeue time.Duration
	if len(st.Batch) > 0 && st.BatchStartedAt != nil && !stickyPause(st) {
		remaining := st.BatchStartedAt.Add(in.deadline()).Sub(in.now)
		if remaining <= 0 {
			st.Phase, st.Reason = api.FabricRolloutPaused, api.FabricRolloutReasonDeadlineExceeded
			st.Stalled = waiting
			st.Message = fmt.Sprintf("Batch %d did not converge within %s: %s; resume the rollout to continue without waiting for them", st.BatchNumber, in.deadline(), summarizeIDs(waiting))
		} else {
			requeue = remaining + time.Second
		}
	}

	candidates, pendingCount := in.candidates(st, names)
	st.PendingSwitches = int32(pendingCount)
	stages, spines, err := rolloutSelectors(in.spec)
	if err != nil {
		st.Phase, st.Reason, st.Message = api.FabricRolloutPaused, "InvalidSpec", err.Error()
		return st, requeue
	}
	sticky := stickyPause(st)
	if sticky {
		// The phase, reason and message stay until an operator resumes.
		return st, 0
	}
	if !in.spec.Paused && len(st.Batch) == 0 && len(candidates) > 0 {
		st.Batch = selectBatch(in, candidates, stages, spines)
		st.BatchNumber++
		st.BatchStartedAt = &metav1.Time{Time: in.now}
		st.Stalled = nil
		requeue = in.deadline() + time.Second
	}
	in.setPhase(st, len(candidates), pendingCount)
	return st, requeue
}

// prune drops failures once the switch's revision changes, and holds once
// a newer revision replaces the held one.
func (in *rolloutInput) prune(st *api.FabricRolloutStatus) {
	st.Failed = slices.DeleteFunc(st.Failed, func(f api.FabricRolloutRelease) bool {
		sw := in.members[f.Switch]
		return sw == nil || sw.Status.SwitchConfigRevision != f.Revision
	})
	st.Held = slices.DeleteFunc(st.Held, func(h api.FabricRolloutRelease) bool {
		return in.members[h.Switch] == nil || pendingRevision(in.members[h.Switch], in.fabric) != h.Revision
	})
}

// operatorActions acts on a new spec.rollout.abort or resume value.
func (in *rolloutInput) operatorActions(st *api.FabricRolloutStatus, names []string) {
	if in.spec.Abort != st.ObservedAbort {
		st.ObservedAbort = in.spec.Abort
		if in.spec.Abort != "" {
			for _, name := range names {
				if rev := pendingRevision(in.members[name], in.fabric); rev != "" {
					st.Held = addRelease(st.Held, api.FabricRolloutRelease{Switch: name, Revision: rev})
				}
			}
			// Released switches the compiler has not written yet are
			// pending and therefore held as well; written ones keep their
			// new revision.
			st.Batch, st.BatchStartedAt, st.Stalled = nil, nil, nil
			st.Phase, st.Reason = api.FabricRolloutAborted, api.FabricRolloutReasonAborted
		}
	}
	if in.spec.Resume == st.ObservedResume {
		return
	}
	st.ObservedResume = in.spec.Resume
	if in.spec.Resume == "" {
		return
	}
	st.Held = nil
	if stickyPause(st) {
		// Stalled switches stay released and converge when they can; the
		// rollout no longer waits for them.
		st.Batch = slices.DeleteFunc(st.Batch, func(r api.FabricRolloutRelease) bool { return slices.Contains(st.Stalled, r.Switch) })
		if len(st.Batch) > 0 {
			st.BatchStartedAt = &metav1.Time{Time: in.now}
		}
	}
	st.Stalled = nil
	st.Phase, st.Reason = api.FabricRolloutProgressing, ""
}

// evaluateBatch removes converged, superseded, failed and departed switches
// from the batch and returns the switches it still waits for and those that
// failed in this step.
func (in *rolloutInput) evaluateBatch(st *api.FabricRolloutStatus) ([]string, []string) {
	var waiting, failedNow []string
	batch := st.Batch[:0:0]
	for _, r := range st.Batch {
		sw := in.members[r.Switch]
		if sw == nil {
			continue // deleted or left the fabric
		}
		switch releaseState(sw, in.configs[r.Switch], r.Revision, in.fabric) {
		case memberDone, memberSuperseded:
		case memberFailed:
			st.Failed = addRelease(st.Failed, r)
			failedNow = append(failedNow, r.Switch)
		default:
			waiting = append(waiting, r.Switch)
			batch = append(batch, r)
		}
	}
	st.Batch = batch
	if len(st.Batch) == 0 {
		st.BatchStartedAt = nil
	}
	return waiting, failedNow
}

// candidates returns the pending switches that may be released next, and
// the number of pending switches.
func (in *rolloutInput) candidates(st *api.FabricRolloutStatus, names []string) ([]string, int) {
	var candidates []string
	pending := 0
	for _, name := range names {
		rev := pendingRevision(in.members[name], in.fabric)
		if rev == "" {
			continue
		}
		pending++
		if containsRelease(st.Held, name, rev) || slices.ContainsFunc(st.Batch, func(r api.FabricRolloutRelease) bool { return r.Switch == name }) {
			continue
		}
		candidates = append(candidates, name)
	}
	return candidates, pending
}

func (in *rolloutInput) setPhase(st *api.FabricRolloutStatus, candidates, pending int) {
	switch {
	case in.spec.Paused && (candidates > 0 || len(st.Batch) > 0):
		st.Phase, st.Reason = api.FabricRolloutPaused, api.FabricRolloutReasonManual
		st.Message = fmt.Sprintf("Paused by spec.rollout.paused; %d switches wait for a newer revision", pending)
	case len(st.Batch) > 0:
		st.Phase, st.Reason = api.FabricRolloutProgressing, api.FabricRolloutReasonBatchReleased
		st.Message = fmt.Sprintf("Batch %d: %s; %d switches wait for a newer revision", st.BatchNumber, summarizeIDs(releaseNames(st.Batch)), pending)
	case len(st.Held) > 0:
		st.Phase, st.Reason = api.FabricRolloutAborted, api.FabricRolloutReasonAborted
		st.Message = fmt.Sprintf("Aborted; %d revisions are held until they change or the rollout is resumed", len(st.Held))
	default:
		st.Phase, st.Reason = api.FabricRolloutComplete, api.FabricRolloutReasonComplete
		st.Message = "No switch waits for a newer revision"
		st.Stalled = nil
	}
	if len(st.Failed) > 0 {
		st.Message += fmt.Sprintf("; failed: %s", summarizeIDs(releaseNames(st.Failed)))
	}
}

func rolloutSelectors(spec *api.FabricRollout) ([]labels.Selector, labels.Selector, error) {
	stages := make([]labels.Selector, 0, len(spec.Stages))
	for _, s := range spec.Stages {
		sel, err := metav1.LabelSelectorAsSelector(&s.Selector)
		if err != nil {
			return nil, nil, fmt.Errorf("stage %s: invalid selector: %w", s.Name, err)
		}
		stages = append(stages, sel)
	}
	spines := labels.Nothing()
	if spec.SpineSelector != nil {
		sel, err := metav1.LabelSelectorAsSelector(spec.SpineSelector)
		if err != nil {
			return nil, nil, fmt.Errorf("spineSelector: %w", err)
		}
		spines = sel
	}
	return stages, spines, nil
}

// selectBatch picks the next batch from the earliest stage that has
// candidates, in name order: at most batchSize switches, at most one spine,
// and never both members of an MLAG pair.
func selectBatch(in rolloutInput, candidates []string, stages []labels.Selector, spines labels.Selector) []api.FabricRolloutRelease {
	stageOf := func(name string) int {
		set := labels.Set(in.members[name].Labels)
		for i, sel := range stages {
			if sel.Matches(set) {
				return i
			}
		}
		return len(stages)
	}
	first := len(stages) + 1
	for _, c := range candidates {
		first = min(first, stageOf(c))
	}
	var batch []api.FabricRolloutRelease
	picked := map[string]bool{}
	spineTaken := false
	for _, c := range candidates {
		if len(batch) >= in.batchSize() {
			break
		}
		if stageOf(c) != first {
			continue
		}
		spine := spines.Matches(labels.Set(in.members[c].Labels))
		if spine && spineTaken {
			continue
		}
		if slices.ContainsFunc(in.peers[c], func(p string) bool { return picked[p] }) {
			continue
		}
		picked[c] = true
		spineTaken = spineTaken || spine
		batch = append(batch, api.FabricRolloutRelease{Switch: c, Revision: pendingRevision(in.members[c], in.fabric)})
	}
	return batch
}

// FabricRolloutReconciler runs the staged rollout of each Fabric with
// spec.rollout. It decides which switches the SwitchConfig compiler may
// write a held revision for, and records every decision in the Fabric's
// status; it holds no state of its own.
type FabricRolloutReconciler struct {
	client.Client
	// Namespace holds the SwitchConfigs. Defaults to sonic-switches.
	Namespace string
	// Now returns the current time. Defaults to time.Now.
	Now func() time.Time
}

// +kubebuilder:rbac:groups=sonic.k8c.io,resources=fabrics,verbs=get;list;watch
// +kubebuilder:rbac:groups=sonic.k8c.io,resources=fabrics/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=sonic.k8c.io,resources=switches,verbs=get;list;watch
// +kubebuilder:rbac:groups=sonic.k8c.io,resources=switchconfigs,verbs=get;list;watch
// +kubebuilder:rbac:groups=sonic.k8c.io,resources=switchmlags,verbs=get;list;watch

func (r *FabricRolloutReconciler) namespace() string {
	if r.Namespace == "" {
		return api.SwitchConfigNamespace
	}
	return r.Namespace
}

func (r *FabricRolloutReconciler) now() time.Time {
	if r.Now == nil {
		return time.Now()
	}
	return r.Now()
}

func (r *FabricRolloutReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	fabric := &api.Fabric{}
	if err := r.Get(ctx, req.NamespacedName, fabric); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if fabric.Spec.Rollout == nil || !fabric.DeletionTimestamp.IsZero() {
		if fabric.Status.Rollout == nil || !fabric.DeletionTimestamp.IsZero() {
			return ctrl.Result{}, nil
		}
		fabric.Status.Rollout = nil
		return ctrl.Result{}, client.IgnoreNotFound(r.Status().Update(ctx, fabric))
	}
	in := rolloutInput{
		fabric: fabric.Name, spec: fabric.Spec.Rollout, now: r.now(),
		members: map[string]*api.Switch{}, configs: map[string]*api.SwitchConfig{}, peers: map[string][]string{},
	}
	switches := &api.SwitchList{}
	if err := r.List(ctx, switches, client.MatchingLabels{api.FabricLabel: fabric.Name}); err != nil {
		return ctrl.Result{}, err
	}
	for i := range switches.Items {
		if sw := &switches.Items[i]; sw.DeletionTimestamp.IsZero() {
			in.members[sw.Name] = sw
		}
	}
	configs := &api.SwitchConfigList{}
	if err := r.List(ctx, configs, client.InNamespace(r.namespace())); err != nil {
		return ctrl.Result{}, err
	}
	for i := range configs.Items {
		if sc := &configs.Items[i]; in.members[sc.Name] != nil {
			in.configs[sc.Name] = sc
		}
	}
	mlags := &api.SwitchMLAGList{}
	if err := r.List(ctx, mlags); err != nil {
		return ctrl.Result{}, err
	}
	for _, m := range mlags.Items {
		a, b := m.Spec.SwitchRef.Name, m.Spec.PeerSwitchRef.Name
		in.peers[a] = append(in.peers[a], b)
		in.peers[b] = append(in.peers[b], a)
	}

	next, requeue := stepRollout(in, fabric.Status.Rollout)
	if !reflect.DeepEqual(fabric.Status.Rollout, next) {
		fabric.Status.Rollout = next
		// Update, not patch: the resourceVersion makes a decision based on
		// an outdated status fail instead of overwriting a newer one.
		if err := r.Status().Update(ctx, fabric); err != nil {
			if apierrors.IsConflict(err) {
				return ctrl.Result{Requeue: true}, nil
			}
			return ctrl.Result{}, fmt.Errorf("update Fabric rollout status: %w", err)
		}
	}
	return ctrl.Result{RequeueAfter: requeue}, nil
}

func (r *FabricRolloutReconciler) SetupWithManager(mgr ctrl.Manager) error {
	switchFabric := func(sw *api.Switch) []reconcile.Request {
		if name := sw.Labels[api.FabricLabel]; name != "" {
			return []reconcile.Request{{NamespacedName: client.ObjectKey{Name: name}}}
		}
		return nil
	}
	bySwitchName := func(ctx context.Context, names ...string) []reconcile.Request {
		var reqs []reconcile.Request
		for _, name := range names {
			sw := &api.Switch{}
			if err := r.Get(ctx, client.ObjectKey{Name: name}, sw); err == nil {
				reqs = append(reqs, switchFabric(sw)...)
			}
		}
		return reqs
	}
	return ctrl.NewControllerManagedBy(mgr).Named("fabricrollout").
		For(&api.Fabric{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		// Old and new objects are both mapped, so a switch that moves to
		// another fabric updates both.
		Watches(&api.Switch{}, handler.EnqueueRequestsFromMapFunc(func(_ context.Context, obj client.Object) []reconcile.Request {
			return switchFabric(obj.(*api.Switch))
		})).
		Watches(&api.SwitchConfig{}, handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []reconcile.Request {
			if obj.GetNamespace() != r.namespace() {
				return nil
			}
			return bySwitchName(ctx, obj.GetName())
		})).
		Watches(&api.SwitchMLAG{}, handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []reconcile.Request {
			m := obj.(*api.SwitchMLAG)
			return bySwitchName(ctx, m.Spec.SwitchRef.Name, m.Spec.PeerSwitchRef.Name)
		})).
		Complete(r)
}

// rolloutSummary is the reason text of a held revision.
func rolloutSummary(fabric, revision string) string {
	return fmt.Sprintf("revision %s waits for its batch in the staged rollout of Fabric %s", revision, fabric)
}
