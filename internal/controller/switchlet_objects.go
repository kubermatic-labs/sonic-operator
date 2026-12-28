// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	switchutil "github.com/kubermatic-labs/sonic-operator/internal/switch_util"
)

// Status of the per-kind objects of a switch delivered by its switchlet.
//
// The manager never dials such a switch, so nothing is observed per object.
// Ready, Synced and their sub-conditions follow from what the switchlet
// reports for the SwitchConfig generation that includes the object. Each
// object has one writer of them:
//
//   - the SwitchConfig compiler (SwitchConfigReconciler), in the same write as
//     Compiled and Applied;
//   - for an object that still carries a finalizer of push delivery
//     (holdsPushFinalizer), the per-kind reconciler, which reports that the
//     recorded operation is held.
//
// The per-kind reconcilers leave every other object alone.

// Reasons of Ready and its sub-conditions, besides those of Compiled and
// Applied, of the switchlet (SwitchConfig condition Configured) and of the
// device facts.
const (
	// objectReasonObserveNotReported: the object is in Observe, and the
	// switchlet does not report what the switch has for it.
	objectReasonObserveNotReported = "ObserveNotReported"
	// objectReasonRuntimeNotReported: the switchlet reports a generation, not
	// the runtime state of each object.
	objectReasonRuntimeNotReported = "RuntimeNotReported"
)

const (
	conditionReady              = "Ready"
	conditionSynced             = "Synced"
	conditionConfigurationReady = "ConfigurationReady"
	conditionRuntimeReady       = "RuntimeReady"
	conditionPersistenceReady   = "PersistenceReady"
	conditionRecoveryReady      = "RecoveryReady"
)

// deliveredBySwitchlet reports whether the Switch name is delivered by its
// switchlet. Without --enable-switchlet-delivery it reads nothing. A missing
// Switch is not, so that the caller reports it as before.
func deliveredBySwitchlet(ctx context.Context, reader client.Reader, name string) (bool, error) {
	if !switchutil.SwitchletDeliveryEnabled() || name == "" {
		return false, nil
	}
	sw := &api.Switch{}
	if err := reader.Get(ctx, client.ObjectKey{Name: name}, sw); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	return switchutil.DeliveredBySwitchlet(sw), nil
}

// holdsPushFinalizer reports whether push delivery left a finalizer on obj
// that only the switch, or an operator, can release.
func holdsPushFinalizer(obj client.Object) bool {
	if _, ok := obj.(*api.SwitchVLAN); ok {
		return controllerutil.ContainsFinalizer(obj, vlanAuthorityFinalizer)
	}
	return controllerutil.ContainsFinalizer(obj, networkRecoveryFinalizer)
}

// pushFinalizerChanged passes updates that hand the status of an object of a
// switchlet switch from the per-kind reconciler to the compiler, or back.
var pushFinalizerChanged = predicate.Funcs{
	UpdateFunc: func(e event.UpdateEvent) bool {
		return holdsPushFinalizer(e.ObjectOld) != holdsPushFinalizer(e.ObjectNew)
	},
	CreateFunc:  func(event.CreateEvent) bool { return false },
	DeleteFunc:  func(event.DeleteEvent) bool { return false },
	GenericFunc: func(event.GenericEvent) bool { return false },
}

// switchletConnectionChanged passes updates of a Switch whose switchlet
// connected or stopped: Ready of its objects depends on it.
var switchletConnectionChanged = predicate.Funcs{
	UpdateFunc: func(e event.UpdateEvent) bool {
		before, ok1 := e.ObjectOld.(*api.Switch)
		after, ok2 := e.ObjectNew.(*api.Switch)
		return ok1 && ok2 && switchutil.DeliveredBySwitchlet(after) && connectionKey(before) != connectionKey(after)
	},
	CreateFunc:  func(event.CreateEvent) bool { return false },
	DeleteFunc:  func(event.DeleteEvent) bool { return false },
	GenericFunc: func(event.GenericEvent) bool { return false },
}

func connectionKey(sw *api.Switch) string {
	c := meta.FindStatusCondition(sw.Status.Conditions, api.SwitchConditionSwitchletConnected)
	if c == nil {
		return ""
	}
	return string(c.Status) + "/" + c.Reason
}

// enqueueDeliveryChange maps a Switch whose spec.configDelivery changed to
// its objects of one kind. A reconciler that leaves the objects of a switchlet
// switch alone does not look at them again by itself.
func enqueueDeliveryChange(c client.Reader, kind string) handler.EventHandler {
	return handler.Funcs{UpdateFunc: func(ctx context.Context, e event.UpdateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
		before, ok1 := e.ObjectOld.(*api.Switch)
		after, ok2 := e.ObjectNew.(*api.Switch)
		if !ok1 || !ok2 || before.UsesSwitchlet() == after.UsesSwitchlet() {
			return
		}
		_, list := compileObjects(kind)
		if err := c.List(ctx, list); err != nil {
			ctrl.LoggerFrom(ctx).Error(err, "listing the objects of a Switch whose delivery changed", "kind", kind)
			return
		}
		_ = meta.EachListItem(list, func(item runtime.Object) error {
			if obj := item.(client.Object); compileSourceSwitch(obj) == after.Name {
				q.Add(reconcile.Request{NamespacedName: client.ObjectKeyFromObject(obj)})
			}
			return nil
		})
	}}
}

// switchletObjects is what the compiler knows about the objects of one
// switchlet switch when it writes their status.
type switchletObjects struct {
	sw *api.Switch
	// config is the SwitchConfig the switch has. Its Generation is 0 when
	// there is none.
	config *api.SwitchConfig
	// desired is the spec compiled now. It differs from the spec of config
	// only while heldReason is set.
	desired *api.SwitchConfigSpec
	// heldReason and heldMessage say why desired is not written, or are
	// empty.
	heldReason, heldMessage string
	// refusal is the switchlet's condition for a generation that it does not
	// apply, or nil.
	refusal *metav1.Condition
	// rollback is why the generation of config was rolled back, and culprit
	// the sourceID of the object whose entry failed; each is empty when it is
	// not known.
	rollback, culprit string
}

// newSwitchletObjects returns the report for the objects of sw, or nil when
// sw is delivered by push.
func newSwitchletObjects(sw *api.Switch, config *api.SwitchConfig, desired *api.SwitchConfigSpec, sources []compileSource, result compileResult, heldReason, heldMessage string) *switchletObjects {
	if !switchutil.DeliveredBySwitchlet(sw) {
		return nil
	}
	p := &switchletObjects{sw: sw, config: config, desired: desired, heldReason: heldReason, heldMessage: heldMessage}
	configured := meta.FindStatusCondition(config.Status.Conditions, api.SwitchConfigConditionConfigured)
	if config.Generation <= 0 || configured == nil || configured.ObservedGeneration != config.Generation || configured.Status != metav1.ConditionFalse {
		return p
	}
	if config.Status.FailedGeneration == config.Generation {
		if configured.Reason == api.SwitchConfigReasonRolledBack {
			p.rollback = configured.Message
			if id, detail := failedSource(configured.Message, sources, result); id != "" {
				p.culprit, p.rollback = id, detail
			}
		}
		return p
	}
	// An applied generation can report Configured False for configuration of
	// dropped objects that the switch kept (DeleteBlocked). It is persisted.
	persisted := meta.FindStatusCondition(config.Status.Conditions, api.SwitchConfigConditionPersisted)
	if persisted == nil || persisted.ObservedGeneration != config.Generation || persisted.Status != metav1.ConditionTrue {
		p.refusal = configured
	}
	return p
}

// contains reports whether the SwitchConfig the switch has includes s as it
// is declared now. While nothing is held it always does. Otherwise the
// compiler wrote this generation of the object before, which it recorded in
// Applied, and nothing else that the object's part depends on changed since.
func (p *switchletObjects) contains(s compileSource) bool {
	if p.heldReason == "" {
		return true
	}
	c := meta.FindStatusCondition(*compileSourceConditions(s.Obj), ConditionApplied)
	return p.config.Generation > 0 && c != nil && c.ObservedGeneration == s.Obj.GetGeneration() && c.Reason != appliedReasonNotCompiled &&
		samePart(s, &p.config.Spec, p.desired)
}

// samePart compares what two specs hold for s, for the kinds whose part can
// change without a new generation of the object: by an annotation (Port), by
// the content of a Secret (System), and by the SwitchVLANVNIs an EVPN object
// refers to or selects.
func samePart(s compileSource, a, b *api.SwitchConfigSpec) bool {
	switch o := s.Obj.(type) {
	case *api.SwitchInterface:
		port := func(spec *api.SwitchConfigSpec) api.SwitchConfigPort {
			for _, p := range spec.Ports {
				if p.Name == o.Spec.NativeName {
					return api.SwitchConfigPort{AdminState: p.AdminState, Speed: p.Speed, MTU: p.MTU, FEC: p.FEC}
				}
			}
			return api.SwitchConfigPort{}
		}
		return equality.Semantic.DeepEqual(port(a), port(b))
	case *api.SwitchSystem:
		return equality.Semantic.DeepEqual(a.System, b.System) && (o.Spec.SNMP == nil || a.SecretRevision == b.SecretRevision)
	case *api.SwitchEVPN, *api.SwitchEVPNPeer:
		return equality.Semantic.DeepEqual(a.VXLAN, b.VXLAN) && equality.Semantic.DeepEqual(a.EVPNPeers, b.EVPNPeers) &&
			equality.Semantic.DeepEqual(l2VNIs(a), l2VNIs(b))
	}
	return true
}

func l2VNIs(spec *api.SwitchConfigSpec) map[uint32]api.SwitchConfigL2VNI {
	out := map[uint32]api.SwitchConfigL2VNI{}
	for _, v := range spec.VLANs {
		if v.L2VNI != nil {
			out[v.ID] = *v.L2VNI
		}
	}
	return out
}

// applied returns the Applied condition of s, or nil to leave the condition
// as it is: the object, or this generation of it, is not in the SwitchConfig
// the switch has.
func (p *switchletObjects) applied(s compileSource, o compileOutcome) *metav1.Condition {
	if p.heldReason != "" && (!o.Compiled || !p.contains(s)) {
		return nil
	}
	c := appliedCondition(o, p.config)
	switch {
	case c.Reason == appliedReasonRolledBack:
		c.Message = p.rollbackMessage(sourceID(s.Kind, s.Obj.GetName()))
	case p.refusal != nil && c.Reason != appliedReasonNotCompiled:
		// The applied generation can be one of push delivery, which the
		// switchlet does not take over.
		c.Status, c.Reason = metav1.ConditionUnknown, appliedReasonPending
		c.Message = fmt.Sprintf("The switchlet does not apply the SwitchConfig generation that includes this object: %s: %s", p.refusal.Reason, p.refusal.Message)
	}
	c.Message = truncateMessage(c.Message)
	return c
}

func (p *switchletObjects) rollbackMessage(id string) string {
	switch {
	case p.rollback == "":
		return "The switch rolled back the SwitchConfig generation that includes this object"
	case p.culprit == id:
		return "The switch rolled back the SwitchConfig generation that includes this object, because this object failed: " + p.rollback
	case p.culprit != "":
		return fmt.Sprintf("The switch rolled back the SwitchConfig generation that includes this object, because another object failed (%s): %s", p.culprit, p.rollback)
	}
	return "The switch rolled back the SwitchConfig generation that includes this object: " + p.rollback
}

// ready returns the Ready condition of s. applied is its Applied condition by
// p.applied. True means that the switchlet applied, verified, confirmed and
// saved the generation that includes this generation of the object, and is
// connected.
func (p *switchletObjects) ready(s compileSource, o compileOutcome, applied *metav1.Condition) metav1.Condition {
	stale, observing := switchletStale(meta.FindStatusCondition(p.sw.Status.Conditions, api.SwitchConditionSwitchletConnected))
	switch {
	case !o.Compiled:
		message := "Not part of the switch's SwitchConfig: " + o.Message
		if s.Kind == "FRRMigration" {
			message += ". A switchlet does not migrate FRR: the FRR mode is set when the switch is provisioned"
		}
		return metav1.Condition{Status: metav1.ConditionFalse, Reason: o.Reason, Message: message}
	case o.Observed:
		return metav1.Condition{Status: metav1.ConditionUnknown, Reason: objectReasonObserveNotReported,
			Message: "The object is in managementPolicy Observe. On a switch delivered by its switchlet it is neither written nor observed: the switchlet leaves its configuration alone and does not report it"}
	case applied == nil:
		return metav1.Condition{Status: metav1.ConditionFalse, Reason: p.heldReason, Message: "The object as it is declared now is not delivered: " + p.heldMessage}
	case applied.Status == metav1.ConditionFalse:
		return metav1.Condition{Status: metav1.ConditionFalse, Reason: applied.Reason, Message: applied.Message}
	case applied.Status == metav1.ConditionTrue:
		if stale != nil && (!observing || !p.reportedReady(s.Obj)) {
			stale.Message = "The switchlet reported the SwitchConfig generation that includes this object as applied. " + stale.Message
			return *stale
		}
		return metav1.Condition{Status: metav1.ConditionTrue, Reason: appliedReasonApplied,
			Message: "The switchlet applied the SwitchConfig generation that includes this object, verified its configuration, confirmed and saved it"}
	case p.refusal != nil:
		return metav1.Condition{Status: metav1.ConditionFalse, Reason: p.refusal.Reason, Message: applied.Message}
	case stale != nil && !observing:
		return metav1.Condition{Status: metav1.ConditionUnknown, Reason: stale.Reason, Message: applied.Message + ". " + stale.Message}
	}
	return metav1.Condition{Status: metav1.ConditionUnknown, Reason: applied.Reason, Message: applied.Message}
}

// reportedReady reports whether the compiler reported this generation of obj
// ready. After a restart the manager needs a moment to see the switchlet renew
// its Lease; Ready does not flap meanwhile.
func (p *switchletObjects) reportedReady(obj client.Object) bool {
	c := meta.FindStatusCondition(*readyConditions(obj), conditionReady)
	return c != nil && c.Status == metav1.ConditionTrue && c.Reason == appliedReasonApplied && c.ObservedGeneration == obj.GetGeneration()
}

// readyConditions are the conditions Ready is in. A SwitchInterface has those
// of its configuration in status.portConfiguration.
func readyConditions(obj client.Object) *[]metav1.Condition {
	if i, ok := obj.(*api.SwitchInterface); ok {
		return &i.Status.PortConfiguration.Conditions
	}
	return compileSourceConditions(obj)
}

// setStatus writes Ready, its sub-conditions and the fields that go with
// them into the status of s. What push delivery observed is cleared: nobody
// reads the switch for the object any more.
func (p *switchletObjects) setStatus(s compileSource, o compileOutcome, applied *metav1.Condition) {
	ready := p.ready(s, o, applied)
	ready.Message = truncateMessage(ready.Message)
	ready.ObservedGeneration = s.Obj.GetGeneration()
	set := func(c metav1.Condition, types ...string) {
		for _, t := range types {
			c.Type = t
			meta.SetStatusCondition(readyConditions(s.Obj), c)
		}
	}
	verified := ready.Status == metav1.ConditionTrue
	runtimeReady := ready
	if verified {
		runtimeReady.Status, runtimeReady.Reason = metav1.ConditionUnknown, objectReasonRuntimeNotReported
		runtimeReady.Message = "The switchlet does not report the runtime state of each object. " +
			"It checks the runtime of some kinds while it applies a generation, and rolls back a generation that breaks it"
	}
	set(ready, conditionReady)
	switch obj := s.Obj.(type) {
	case *api.SwitchVLAN:
		set(ready, conditionSynced)
		p.setVLANStatus(obj, verified)
	case *api.SwitchPortBreakout:
		set(ready, conditionConfigurationReady, conditionPersistenceReady)
		set(runtimeReady, conditionRuntimeReady)
		meta.RemoveStatusCondition(&obj.Status.Conditions, "Progressing")
		obj.Status = api.SwitchPortBreakoutStatus{
			ObservedGeneration: obj.Generation, TargetIdentity: obj.Status.TargetIdentity, PreviousChildren: obj.Status.PreviousChildren, Pending: obj.Status.Pending,
			ConfigurationVerified: verified, PersistenceVerified: verified, Message: ready.Message, Conditions: obj.Status.Conditions,
		}
	case *api.SwitchManagement, *api.SwitchSystem:
		// A confirmed generation leaves nothing to recover.
		set(ready, conditionConfigurationReady, conditionPersistenceReady, conditionRecoveryReady)
		set(runtimeReady, conditionRuntimeReady)
		_, st := hostFields(obj)
		*st = api.HostResourceStatus{ObservedGeneration: s.Obj.GetGeneration(), ConfigurationVerified: verified, PersistenceVerified: verified, Conditions: st.Conditions}
	default:
		set(ready, conditionSynced, conditionConfigurationReady, conditionPersistenceReady)
		set(runtimeReady, conditionRuntimeReady)
		_, st, _ := networkFields(obj)
		*st = api.NetworkResourceStatus{ObservedGeneration: s.Obj.GetGeneration(), Exists: verified, ConfigurationVerified: verified, PersistenceVerified: verified, Conditions: st.Conditions}
	}
}

// clearPortConfiguration drops what a SwitchInterface reports about port
// configuration that it no longer declares.
func (r *SwitchConfigReconciler) clearPortConfiguration(ctx context.Context, obj client.Object) error {
	i, ok := obj.(*api.SwitchInterface)
	if !ok || !i.DeletionTimestamp.IsZero() || holdsPushFinalizer(i) || equality.Semantic.DeepEqual(i.Status.PortConfiguration, api.NetworkResourceStatus{}) {
		return nil
	}
	original := i.DeepCopy()
	i.Status.PortConfiguration = api.NetworkResourceStatus{}
	if err := r.Status().Patch(ctx, i, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{})); err != nil {
		return client.IgnoreNotFound(fmt.Errorf("clear the port configuration status of SwitchInterface %s: %w", i.Name, err))
	}
	return nil
}

// setVLANStatus sets the members from the switchlet's report of the applied
// generation, or clears them. status.ownerID and status.targetIdentity belong
// to the authority that push delivery took.
func (p *switchletObjects) setVLANStatus(v *api.SwitchVLAN, verified bool) {
	st := &v.Status
	st.ObservedGeneration, st.AdoptionDigest = v.Generation, ""
	st.RuntimeVerified, st.PersistenceVerified = false, verified
	st.Exists, st.Members = nil, nil
	if !verified {
		return
	}
	if _, ok := (vlanDelivery{switchlet: true, config: p.config}).reported(v); !ok {
		return
	}
	i := slices.IndexFunc(p.config.Status.VLANs.Items, func(item api.SwitchConfigVLANStatus) bool { return item.ID == v.Spec.VLANID })
	st.Exists, st.Members = ptrTo(true), slices.Clone(p.config.Status.VLANs.Items[i].Members)
}

// rollbackPhase ends where the transaction engine's reason of a rollback goes
// on with the error of the phase that failed. The agent starts that error
// with the source of the entry that failed.
var rollbackPhase = regexp.MustCompile(`\b(?:apply failed|verification failed|verification failed at confirmation): (?:out of time, [^:]*: )?(?:the switch is not ready for the generation yet: )?`)

// failedSource returns the sourceID of the object whose entry a rollback
// message names as the one that failed, and what the message says from there
// on, or "". The switchlet reports the
// failure of a generation as text only: a message without an entry (the
// deadline passed, a daemon stopped) names no object, and neither does one
// whose entry belongs to none of the sources.
func failedSource(message string, sources []compileSource, result compileResult) (id, detail string) {
	at := rollbackPhase.FindStringIndex(message)
	if at == nil {
		return "", ""
	}
	message = message[at[1]:]
	for _, s := range sources {
		id := sourceID(s.Kind, s.Obj.GetName())
		if o := result.Outcomes[id]; !o.Compiled || o.Observed {
			continue
		}
		entry := switchletEntry(s)
		if entry == "" {
			continue
		}
		if rest, ok := strings.CutPrefix(message, entry); ok && (strings.HasPrefix(rest, ": ") || strings.HasPrefix(rest, " failed: ") || strings.HasPrefix(rest, " refused: ")) {
			return id, message
		}
	}
	return "", ""
}

// switchletEntry is the source that the switchlet gives the entry it derives
// for s (switchlet.Translate), or "".
func switchletEntry(s compileSource) string {
	switch o := s.Obj.(type) {
	case *api.SwitchVLAN:
		return s.Kind + "/" + strconv.FormatUint(uint64(o.Spec.VLANID), 10)
	case *api.SwitchVLANVNI:
		return s.Kind + "/" + string(o.Spec.Tunnel) + "/" + strconv.FormatUint(uint64(o.Spec.VLANID), 10)
	case *api.SwitchManagement:
		name := o.Spec.Interface
		if name == "" {
			name = "eth0"
		}
		return s.Kind + "/" + name
	case *api.SwitchSystem:
		return s.Kind + "/system"
	case *api.SwitchPortBreakout:
		return ""
	}
	_, target, err := networkDesired(s.Kind, s.Obj)
	if err != nil {
		return ""
	}
	if s.Kind == "EVPNPeer" {
		target = strings.Replace(target, "|", "/", 1)
	}
	return s.Kind + "/" + target
}
