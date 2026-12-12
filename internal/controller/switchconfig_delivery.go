// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	agentclient "github.com/kubermatic-labs/sonic-operator/internal/agent/agent_client/client"
	agenterrors "github.com/kubermatic-labs/sonic-operator/internal/agent/errors"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
	switchutil "github.com/kubermatic-labs/sonic-operator/internal/switch_util"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// switchConfigDeliveredKinds are the kinds whose writes go through
// SwitchConfig delivery when it is enabled. Each is a network kind whose
// complete pre-write check sequence (NetworkReconciler) runs for the
// delivery and whose last checks can be repeated immediately before the
// generation is sent.
//
// Kinds that stay on their per-kind write path:
//   - Port: SwitchInterface also carries admin state, written by the
//     SwitchInterface reconciler, so one source would have two writers.
//   - MLAG and EVPNPeer: the write is guarded by a peer freshness check bound
//     to the moment of the per-object write.
//   - EVPN: its resolved mapping snapshot is guarded by a dependency freshness
//     check bound to the moment of the per-object write.
//   - FRRMigration: the write is approved against an observation taken in the
//     same reconcile.
//   - VLAN, PortBreakout, Management and System: they use their own agent
//     RPCs, journals and recovery, not EnsureNetworkResource.
var switchConfigDeliveredKinds = map[string]bool{
	"PortChannel": true, "VRF": true, "L3Interface": true, "StaticRoute": true, "BGP": true, "BGPPeer": true, "DHCPRelay": true,
	"ACLPolicy": true, "ACLBinding": true, "QoSMap": true, "Scheduler": true, "QoSBinding": true,
	"BufferPool": true, "BufferProfile": true, "BufferPG": true, "BufferQueue": true,
	"VXLANTunnel": true, "VLANVNI": true,
}

func switchConfigDelivers(kind string) bool { return switchConfigDeliveredKinds[kind] }

// Reasons of the Applied condition and the SwitchConfig conditions written by
// the delivery.
const (
	appliedReasonFailed         = "ApplyFailed"
	appliedReasonOutcomeUnknown = "WriteOutcomeUnknown"
	appliedReasonNotVerified    = "NotVerified"

	networkReasonSwitchConfigStaged  = "SwitchConfigStaged"
	networkReasonSwitchConfigPending = "SwitchConfigPending"

	switchConfigReasonApplied = "Applied"
	switchConfigReasonPending = "Pending"
	switchConfigReasonFailed  = "Failed"

	// switchConfigDeliveryRetry is the first retry after a round that left
	// the generation unapplied. Each further unapplied round of the same
	// generation doubles it, up to switchConfigDeliveryMaxRetry, so that an
	// object that stays gated or keeps failing does not keep every object of
	// the switch on a 15-second observation cycle.
	switchConfigDeliveryRetry    = 15 * time.Second
	switchConfigDeliveryMaxRetry = 5 * time.Minute

	// switchConfigConfirmInterval is the wait before each confirmation of
	// a transactional generation. The agent refuses a confirmation that
	// arrives within its settle time after verification
	// (-transaction-confirm-settle), so that a change that cuts the
	// management path with a delay is not confirmed before the cut shows;
	// the controller sends it again, each time over a new connection,
	// until the agent accepts it or rolls the generation back.
	switchConfigConfirmInterval = 2 * time.Second
	// switchConfigConfirmTimeout bounds the confirmation attempts of one
	// round. The agent's deadline ends them earlier.
	switchConfigConfirmTimeout = 5 * time.Minute
)

// confirm confirms a generation that the agent's transaction engine applied
// and verified: the engine rolls it back unless the same generation arrives
// again over a new connection before its deadline. Reaching the agent again
// is the proof that the change kept the management path. A confirmation
// sent too early is answered with CONFIRMATION_REQUIRED again; it is
// repeated after an interval, over a new connection each time. A non-empty
// problem means the confirmation could not be sent; results and err are
// always those of the last send.
func (d *SwitchConfigDelivery) confirm(ctx context.Context, connect func() (agentclient.SwitchConfigClient, string), delivery *agent.SwitchConfigDelivery, results []agent.SwitchConfigEntryResult, err error) ([]agent.SwitchConfigEntryResult, string, error) {
	interval, timeout := d.ConfirmInterval, d.ConfirmTimeout
	if interval <= 0 {
		interval = switchConfigConfirmInterval
	}
	if timeout <= 0 {
		timeout = switchConfigConfirmTimeout
	}
	for stop := time.Now().Add(timeout); results != nil && agentclient.SwitchConfigStatusCode(err) == agenterrors.CONFIRMATION_REQUIRED && time.Now().Before(stop); {
		select {
		case <-ctx.Done():
			return results, fmt.Sprintf("the round ended (%v)", ctx.Err()), err
		case <-time.After(interval):
		}
		deliverer, problem := connect()
		if deliverer == nil {
			return results, fmt.Sprintf("a new connection failed (%s)", problem), err
		}
		results, err = deliverer.ApplySwitchConfig(ctx, delivery)
	}
	return results, "", err
}

// SwitchConfigDelivery sends each SwitchConfig generation to the switch's
// agent over the existing mTLS channel and reports the outcome in the
// SwitchConfig status and in the Applied condition of every source object.
//
// Every object of a delivered kind passes the same per-kind check sequence as
// with the per-kind write path, including recovery of a recorded operation,
// target binding, claims, write gates and the recovery finalizer. Only the
// Ensure call is replaced: the checked requests of one generation are sent
// together and the agent dispatches each to its EnsureNetworkResource
// backend, gates and journal.
type SwitchConfigDelivery struct {
	// Network carries the manager write gates and the agent client factory
	// for the per-kind checks. Its Kind is set per object.
	Network NetworkReconciler

	// ConfirmInterval and ConfirmTimeout override
	// switchConfigConfirmInterval and switchConfigConfirmTimeout.
	ConfirmInterval time.Duration
	ConfirmTimeout  time.Duration

	mu sync.Mutex
	// unapplied counts consecutive unapplied rounds per switch for the
	// current generation; it sets the retry backoff.
	unapplied map[string]unappliedRounds
}

type unappliedRounds struct {
	generation int64
	rounds     int
}

// retryAfter returns when to run the next round for a switch: zero once the
// generation is applied, otherwise a backoff that starts at
// switchConfigDeliveryRetry for each new generation.
func (d *SwitchConfigDelivery) retryAfter(switchName string, generation int64, applied bool) time.Duration {
	d.mu.Lock()
	defer d.mu.Unlock()
	if applied {
		delete(d.unapplied, switchName)
		return 0
	}
	if d.unapplied == nil {
		d.unapplied = map[string]unappliedRounds{}
	}
	u := d.unapplied[switchName]
	if u.generation != generation {
		u = unappliedRounds{generation: generation}
	}
	u.rounds++
	d.unapplied[switchName] = u
	delay := switchConfigDeliveryRetry
	for i := 1; i < u.rounds && delay < switchConfigDeliveryMaxRetry; i++ {
		delay *= 2
	}
	return min(delay, switchConfigDeliveryMaxRetry)
}

// forget drops the backoff state of a deleted switch.
func (d *SwitchConfigDelivery) forget(switchName string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.unapplied, switchName)
}

// sourceApply is the delivery state of one compiled source object.
type sourceApply struct {
	applied, configured, running, persisted bool
	// status and reason describe the Applied condition when not applied.
	status  metav1.ConditionStatus
	reason  string
	message string
}

func (s sourceApply) condition() *metav1.Condition {
	if s.applied {
		return &metav1.Condition{Type: ConditionApplied, Status: metav1.ConditionTrue, Reason: appliedReasonApplied, Message: "The switch applied this object's part of the SwitchConfig generation"}
	}
	return &metav1.Condition{Type: ConditionApplied, Status: s.status, Reason: s.reason, Message: truncateMessage(s.message)}
}

func pendingApply(message string) sourceApply {
	return sourceApply{status: metav1.ConditionUnknown, reason: appliedReasonPending, message: message}
}

func failedApply(reason, message string) sourceApply {
	return sourceApply{status: metav1.ConditionFalse, reason: reason, message: message}
}

// truncateMessage keeps condition messages within the API limit.
func truncateMessage(m string) string {
	const limit = 2048
	if len(m) > limit {
		return m[:limit-3] + "..."
	}
	return m
}

// deliveryReport is the outcome of one delivery round for one generation.
type deliveryReport struct {
	sources map[string]sourceApply
	applied bool
	// rolledBack: the switch rolled the generation back and latched it.
	rolledBack bool
}

// stagedEntry is one checked request waiting to be sent.
type stagedEntry struct {
	id      string
	kind    string
	obj     client.Object
	sw      *api.Switch
	target  string
	request *agent.NetworkRequest
}

func (d *SwitchConfigDelivery) network(kind string) *NetworkReconciler {
	r := d.Network
	r.Kind = kind
	r.DeliverThroughSwitchConfig = true
	return &r
}

// deliver runs one delivery round for generation sc.Generation and writes
// the SwitchConfig status.
func (d *SwitchConfigDelivery) deliver(ctx context.Context, sc *api.SwitchConfig, sources []compileSource, result compileResult) (*deliveryReport, error) {
	report := &deliveryReport{sources: map[string]sourceApply{}}
	if sc.Generation <= 0 || sc.UID == "" {
		return report, nil
	}
	var staged []*stagedEntry
	for _, s := range sources {
		id := sourceID(s.Kind, s.Obj.GetName())
		outcome, ok := result.Outcomes[id]
		if !ok || !outcome.Compiled || outcome.Observed {
			continue
		}
		if !switchConfigDelivers(s.Kind) {
			report.sources[id] = perKindApply(s)
			continue
		}
		state, entry := d.stage(ctx, sc, s, id)
		report.sources[id] = state
		if entry != nil {
			staged = append(staged, entry)
		}
	}
	staged = d.recheck(ctx, staged, report)
	if len(staged) > 0 && sc.Status.FailedGeneration == sc.Generation {
		// The switch latched this generation; it is not sent again until
		// the generation changes.
		for _, e := range staged {
			report.sources[e.id] = failedApply(appliedReasonRolledBack, fmt.Sprintf("The switch rolled back generation %d; it is not attempted again until the SwitchConfig changes", sc.Generation))
		}
		staged = nil
	}
	if len(staged) > 0 {
		if err := d.writeStatus(ctx, sc, func(st *api.SwitchConfigStatus) { st.AttemptedGeneration = sc.Generation }); err != nil {
			return nil, err
		}
		d.send(ctx, sc, staged, report)
	}
	return report, d.writeStatus(ctx, sc, func(st *api.SwitchConfigStatus) { report.summarize(sc.Generation, st) })
}

// stage runs the full per-kind check sequence for one object. If every check
// passes, the request is returned for the generation instead of being written.
func (d *SwitchConfigDelivery) stage(ctx context.Context, sc *api.SwitchConfig, s compileSource, id string) (sourceApply, *stagedEntry) {
	nr := d.network(s.Kind)
	var entry *stagedEntry
	stage := &networkStage{bind: true}
	stage.run = func(obj client.Object, sw *api.Switch, target string, desired *agent.NetworkRequest) (string, string) {
		// Only the object revision that was compiled into this generation
		// may be delivered with it.
		if obj.GetUID() != s.Obj.GetUID() || obj.GetGeneration() != s.Obj.GetGeneration() {
			return networkReasonSwitchConfigPending, "The object changed after the SwitchConfig generation was compiled"
		}
		request := *desired
		request.Spec = append([]byte(nil), desired.Spec...)
		entry = &stagedEntry{id: id, kind: s.Kind, obj: obj.DeepCopyObject().(client.Object), sw: sw.DeepCopy(), target: target, request: &request}
		return networkReasonSwitchConfigStaged, fmt.Sprintf("All checks passed; staged for SwitchConfig generation %d", sc.Generation)
	}
	out := &networkOutcome{}
	_, err := nr.reconcileNetwork(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(s.Obj)}, stage, out)
	if err == nil {
		err = out.Err
	}
	switch {
	case err != nil:
		reason := out.Reason
		if reason == "" {
			reason = appliedReasonFailed
		}
		return failedApply(reason, err.Error()), nil
	case out.InSync:
		return networkApply(out.Status, networkRuntimeManaged(s.Obj)), nil
	case entry != nil:
		return pendingApply("Staged for the SwitchConfig generation"), entry
	case out.Reason == "WritesDisabled":
		return failedApply(out.Reason, "Writes are disabled by the manager write gates or the object's managementPolicy"), nil
	default:
		return pendingApply(out.Reason + ": " + out.Message), nil
	}
}

// recheck repeats the claim and freshness checks that guard a write
// immediately before the generation is sent, and requires one switch
// identity and endpoint for the whole generation.
func (d *SwitchConfigDelivery) recheck(ctx context.Context, staged []*stagedEntry, report *deliveryReport) []*stagedEntry {
	var kept []*stagedEntry
	for _, e := range staged {
		nr := d.network(e.kind)
		if err := nr.checkNetworkClaims(ctx, e.obj, e.sw, e.target); err != nil {
			report.sources[e.id] = failedApply("ConflictingClaim", err.Error())
			continue
		}
		if err := nr.checkNetworkCurrent(ctx, e.obj, e.sw, e.target); err != nil {
			report.sources[e.id] = pendingApply("TargetChanged: " + err.Error())
			continue
		}
		if len(kept) > 0 && !sameSwitchTarget(kept[0].sw, e.sw) {
			report.sources[e.id] = pendingApply("The switch identity or endpoint changed while the generation was staged")
			continue
		}
		kept = append(kept, e)
	}
	return kept
}

func sameSwitchTarget(a, b *api.Switch) bool {
	return a.Name == b.Name && a.UID == b.UID && reflect.DeepEqual(a.Spec.Management, b.Spec.Management) && a.Spec.MacAddress == b.Spec.MacAddress
}

// send delivers the staged entries as one generation and records each result.
func (d *SwitchConfigDelivery) send(ctx context.Context, sc *api.SwitchConfig, staged []*stagedEntry, report *deliveryReport) {
	fail := func(reason, message string) {
		for _, e := range staged {
			report.sources[e.id] = failedApply(reason, message)
		}
	}
	sw := staged[0].sw
	factory := d.Network.NewAgentClient
	if factory == nil {
		factory = switchutil.NewAgentClientFromSwitchRef
	}
	// connect opens a new connection; each call is a new transport, which
	// is what makes a repeated send a confirmation.
	var current agentclient.SwitchAgentClient
	defer func() {
		if current != nil {
			if err := closeAgentClient(current); err != nil {
				ctrl.LoggerFrom(ctx).Error(err, "close agent client")
			}
		}
	}()
	connect := func() (agentclient.SwitchConfigClient, string) {
		if current != nil {
			if err := closeAgentClient(current); err != nil {
				ctrl.LoggerFrom(ctx).Error(err, "close agent client")
			}
			current = nil
		}
		a, err := factory(ctx, networkBoundReader{Reader: d.Network.APIReader, target: sw}, &corev1.LocalObjectReference{Name: sw.Name}, "")
		if err != nil {
			return nil, fmt.Sprintf("connect to the agent: %v", err)
		}
		if a == nil || (reflect.ValueOf(a).Kind() == reflect.Pointer && reflect.ValueOf(a).IsNil()) {
			return nil, "agent client is nil"
		}
		current = a
		deliverer, ok := a.(agentclient.SwitchConfigClient)
		if !ok {
			return nil, "agent client does not support SwitchConfig delivery"
		}
		return deliverer, ""
	}
	deliverer, problem := connect()
	if deliverer == nil {
		fail(appliedReasonFailed, problem)
		return
	}
	delivery := &agent.SwitchConfigDelivery{SwitchConfigUID: string(sc.UID), Generation: sc.Generation}
	for _, e := range staged {
		delivery.Entries = append(delivery.Entries, agent.SwitchConfigEntry{Source: e.id, Network: e.request})
	}
	results, err := deliverer.ApplySwitchConfig(ctx, delivery)
	results, problem, err = d.confirm(ctx, connect, delivery, results, err)
	if problem != "" {
		fail(appliedReasonOutcomeUnknown, fmt.Sprintf("generation %d awaits confirmation, but %s; the switch rolls it back at the deadline", sc.Generation, problem))
		return
	}
	if results == nil {
		message := "no result"
		if err != nil {
			message = err.Error()
		}
		fail(appliedReasonOutcomeUnknown, fmt.Sprintf("deliver SwitchConfig generation %d (outcome may be pending): %s", sc.Generation, message))
		return
	}
	switch agentclient.SwitchConfigStatusCode(err) {
	case agenterrors.CONFIRMATION_REQUIRED:
		for _, e := range staged {
			report.sources[e.id] = pendingApply(fmt.Sprintf("Applied by the switch, not confirmed: %v", err))
		}
		return
	case agenterrors.ROLLED_BACK:
		report.rolledBack = true
		fail(appliedReasonRolledBack, err.Error())
		return
	}
	for i, e := range staged {
		r := results[i]
		switch {
		case !r.Attempted:
			message := "Not attempted"
			if r.Status != nil && r.Status.Message != "" {
				message = "Not attempted: " + r.Status.Message
			}
			report.sources[e.id] = pendingApply(message)
		case r.Failed():
			message := "the agent returned no result"
			if r.Status != nil && r.Status.Code != 0 {
				message = r.Status.String()
			}
			state := failedApply(appliedReasonFailed, message)
			if r.Network != nil {
				state.configured, state.running, state.persisted = r.Network.ConfigurationVerified, r.Network.RuntimeVerified, r.Network.PersistenceVerified
			}
			report.sources[e.id] = state
		default:
			report.sources[e.id] = networkApply(api.NetworkResourceStatus{Exists: r.Network.Exists, ConfigurationVerified: r.Network.ConfigurationVerified, RuntimeVerified: r.Network.RuntimeVerified, PersistenceVerified: r.Network.PersistenceVerified}, networkRuntimeManaged(e.obj))
		}
	}
}

// networkRuntimeManaged mirrors the in-sync rule of the per-kind reconciler:
// traditional BGP also needs runtime evidence.
func networkRuntimeManaged(obj client.Object) bool {
	bgp, ok := obj.(*api.SwitchBGP)
	return ok && bgp.Spec.Mode == "Traditional"
}

// networkApply applies the per-kind in-sync rule to verification evidence.
func networkApply(st api.NetworkResourceStatus, runtimeManaged bool) sourceApply {
	s := sourceApply{configured: st.ConfigurationVerified, running: st.RuntimeVerified, persisted: st.PersistenceVerified}
	if st.Exists && st.ConfigurationVerified && st.PersistenceVerified && (!runtimeManaged || st.RuntimeVerified) {
		s.applied = true
		return s
	}
	s.status, s.reason = metav1.ConditionFalse, appliedReasonNotVerified
	s.message = fmt.Sprintf("The agent reports exists=%t, configurationVerified=%t, runtimeVerified=%t, persistenceVerified=%t", st.Exists, st.ConfigurationVerified, st.RuntimeVerified, st.PersistenceVerified)
	return s
}

// perKindApply derives the state of an object that its own reconciler writes
// from the status that reconciler reports for the object's generation.
func perKindApply(s compileSource) sourceApply {
	obj := s.Obj
	gen := obj.GetGeneration()
	readyAt := func(conditionType string) (bool, string) {
		c := meta.FindStatusCondition(*compileSourceConditions(obj), conditionType)
		if c == nil {
			return false, fmt.Sprintf("Waiting for the %s reconciler to report %s", s.Kind, conditionType)
		}
		if c.ObservedGeneration != gen {
			return false, fmt.Sprintf("Waiting for the %s reconciler to report %s for generation %d", s.Kind, conditionType, gen)
		}
		return c.Status == metav1.ConditionTrue, fmt.Sprintf("%s reconciler reports %s=%s: %s: %s", s.Kind, conditionType, c.Status, c.Reason, c.Message)
	}
	switch s.Kind {
	case compileKindVLAN, compileKindBreakout, compileKindManagement, compileKindSystem:
		if ok, message := readyAt("Ready"); !ok {
			return pendingApply(message)
		}
		return sourceApply{applied: true, configured: true, running: true, persisted: true}
	}
	_, status, _ := networkFields(obj)
	state := sourceApply{applied: true, configured: true, running: true, persisted: true}
	if port, ok := obj.(*api.SwitchInterface); !ok || port.Spec.Speed != nil || port.Spec.MTU != nil || port.Spec.FEC != "" {
		if status.ObservedGeneration != gen {
			return pendingApply(fmt.Sprintf("Waiting for the %s reconciler to observe generation %d", s.Kind, gen))
		}
		state = networkApply(*status, networkRuntimeManaged(obj))
		if !state.applied {
			return pendingApply(fmt.Sprintf("Waiting for the %s reconciler: %s", s.Kind, state.message))
		}
	}
	if obj.GetAnnotations()[interfaceManageAdminAnnotation] == "true" {
		if _, ok := obj.(*api.SwitchInterface); ok {
			if ok, message := readyAt("AdminPersistenceReady"); !ok {
				return pendingApply(message)
			}
		}
	}
	return state
}

// summarize writes generations and the Configured, Running and Persisted
// conditions for the delivered generation.
func (r *deliveryReport) summarize(generation int64, st *api.SwitchConfigStatus) {
	ids := make([]string, 0, len(r.sources))
	for id := range r.sources {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	r.applied = true
	var blocking, failed []string
	configured, running, persisted := true, true, true
	for _, id := range ids {
		s := r.sources[id]
		configured = configured && s.configured
		running = running && s.running
		persisted = persisted && s.persisted
		if s.applied {
			continue
		}
		r.applied = false
		blocking = append(blocking, id)
		if s.status == metav1.ConditionFalse {
			failed = append(failed, id+": "+s.reason)
		}
	}
	// attemptedGeneration is written before a generation is sent (deliver).
	// A round that sends nothing, because every object is still being
	// bound, pending, gated or in conflict, attempts nothing and leaves it
	// unchanged. The one exception is a generation found verified on the
	// switch without a send: the switch holds it, so it counts as attempted
	// and attemptedGeneration never trails appliedGeneration.
	if r.rolledBack {
		st.FailedGeneration = generation
	}
	if r.applied {
		st.AppliedGeneration = generation
		if st.AttemptedGeneration < generation {
			st.AttemptedGeneration = generation
		}
	}
	reason, message := switchConfigReasonApplied, fmt.Sprintf("Generation %d: %d objects verified", generation, len(ids))
	switch {
	case len(failed) > 0:
		reason, message = switchConfigReasonFailed, fmt.Sprintf("Generation %d: %s", generation, summarizeIDs(failed))
	case len(blocking) > 0:
		reason, message = switchConfigReasonPending, fmt.Sprintf("Generation %d: waiting for %s", generation, summarizeIDs(blocking))
	}
	for _, c := range []struct {
		name string
		ok   bool
	}{{api.SwitchConfigConditionConfigured, configured}, {api.SwitchConfigConditionRunning, running}, {api.SwitchConfigConditionPersisted, persisted}} {
		status := metav1.ConditionFalse
		if c.ok {
			status = metav1.ConditionTrue
		}
		condReason := reason
		if c.ok {
			condReason = switchConfigReasonApplied
		}
		meta.SetStatusCondition(&st.Conditions, metav1.Condition{Type: c.name, Status: status, Reason: condReason, Message: truncateMessage(message), ObservedGeneration: generation})
	}
}

func summarizeIDs(ids []string) string {
	const shown = 5
	if len(ids) <= shown {
		return strings.Join(ids, ", ")
	}
	return fmt.Sprintf("%s and %d more", strings.Join(ids[:shown], ", "), len(ids)-shown)
}

func (d *SwitchConfigDelivery) writeStatus(ctx context.Context, sc *api.SwitchConfig, mutate func(*api.SwitchConfigStatus)) error {
	original := sc.DeepCopy()
	mutate(&sc.Status)
	if reflect.DeepEqual(original.Status, sc.Status) {
		return nil
	}
	if err := d.Network.Status().Patch(ctx, sc, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{})); err != nil {
		return fmt.Errorf("update SwitchConfig status: %w", err)
	}
	return nil
}

// source returns the delivery state of one source; a nil report has none.
func (r *deliveryReport) source(id string) (sourceApply, bool) {
	if r == nil {
		return sourceApply{}, false
	}
	s, ok := r.sources[id]
	return s, ok
}
