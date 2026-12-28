// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/go-logr/logr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
	"github.com/kubermatic-labs/sonic-operator/internal/devicefacts"
)

// A switchlet reports the device facts in status.device and
// status.interfaces of its SwitchConfig, and the manager copies them into the
// Switch and its SwitchInterfaces: it never dials the switch. The report is
// input from the switch. It is checked again here, it is only read for the
// Switch that controls the SwitchConfig, and it only creates SwitchInterfaces
// and changes the status of those of the same switch. Nothing is deleted
// because a report does not list it.

// Reasons of DeviceReported on the Switch and Observed on a SwitchInterface.
const (
	factsReasonReported      = "Reported"
	factsReasonNotReported   = "NotReported"
	factsReasonNotConnected  = "SwitchletNotConnected"
	factsReasonObserving     = "SwitchletObserving"
	factsReasonIncomplete    = "ReportNotTakenOver"
	factsReasonPortMissing   = "PortNotReported"
	factsReasonIdentity      = "IdentityConflict"
	factsReasonConfigMissing = "NoSwitchConfig"
	factsReasonNoSwitch      = "NoSwitch"
)

const (
	// switchletCreateBatch is the most SwitchInterfaces one pass creates, so
	// that a new switch with many ports does not hold up the others.
	switchletCreateBatch = 64
	// switchletMaxInterfaces is the most SwitchInterfaces a switch may have
	// before its report creates no more: a report that names other ports
	// every time must not fill the cluster with objects.
	switchletMaxInterfaces = 2 * api.SwitchConfigMaxInterfaces
	// switchletFactsRetry is the wait after a report that could not be taken
	// over completely because of kube-apiserver.
	switchletFactsRetry = 10 * time.Second
	// switchletInterfaceResync only guards against a lost event.
	switchletInterfaceResync = 10 * time.Minute
)

// switchConfigNotOnlyFacts drops SwitchConfig updates that change nothing but
// the device facts: they change neither what is compiled nor how far a
// generation got.
var switchConfigNotOnlyFacts = predicate.Funcs{
	UpdateFunc: func(e event.UpdateEvent) bool {
		before, ok1 := e.ObjectOld.(*api.SwitchConfig)
		after, ok2 := e.ObjectNew.(*api.SwitchConfig)
		return !ok1 || !ok2 || !devicefacts.OnlyChange(before, after)
	},
}

// switchletFactsChanged passes the SwitchConfig events that may change the
// facts of a Switch.
var switchletFactsChanged = predicate.Funcs{
	UpdateFunc: func(e event.UpdateEvent) bool {
		before, ok1 := e.ObjectOld.(*api.SwitchConfig)
		after, ok2 := e.ObjectNew.(*api.SwitchConfig)
		return !ok1 || !ok2 || before.UID != after.UID || devicefacts.Changed(before, after) || !reflect.DeepEqual(before.OwnerReferences, after.OwnerReferences)
	},
}

// switchletReport returns the SwitchConfig that holds the facts of s, or why
// there is none.
func switchletReport(ctx context.Context, c client.Reader, namespace string, s *api.Switch) (*api.SwitchConfig, *metav1.Condition, error) {
	sc := &api.SwitchConfig{}
	err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: s.Name}, sc)
	if client.IgnoreNotFound(err) != nil {
		return nil, nil, err
	}
	owner := metav1.GetControllerOf(sc)
	switch {
	case apierrors.IsNotFound(err) || owner == nil || owner.Kind != "Switch" || owner.UID != s.UID:
		return nil, &metav1.Condition{Status: metav1.ConditionUnknown, Reason: factsReasonConfigMissing,
			Message: fmt.Sprintf("Switch %s has no SwitchConfig in %s, in whose status its switchlet reports the device. The compiler writes the first one, also without any device object, unless the Switch is paused; see the Compiled condition of the Switch", s.Name, namespace)}, nil
	case sc.Status.Device == nil && len(sc.Status.Interfaces) == 0:
		return nil, &metav1.Condition{Status: metav1.ConditionUnknown, Reason: factsReasonNotReported,
			Message: "The switchlet has not reported the device yet. It does so within a minute after it connected; an agent of an earlier release does not report it"}, nil
	}
	return sc, nil, nil
}

// switchletStale returns the condition of facts whose switchlet is not
// connected, by the Switch's SwitchletConnected condition c, or nil.
// observing is set while the manager cannot tell yet, after it started.
func switchletStale(c *metav1.Condition) (stale *metav1.Condition, observing bool) {
	if c != nil && c.Status == metav1.ConditionTrue {
		return nil, false
	}
	if c == nil || c.Reason == switchletReasonObserving {
		return &metav1.Condition{Status: metav1.ConditionUnknown, Reason: factsReasonObserving,
			Message: "The manager has not seen the switchlet renew its Lease yet; what is reported here is the last report"}, true
	}
	return &metav1.Condition{Status: metav1.ConditionUnknown, Reason: factsReasonNotConnected,
		Message: fmt.Sprintf("The switchlet is not connected (SwitchletConnected: %s); what is reported here is its last report and may be out of date", c.Reason)}, false
}

// copySwitchletFacts copies the report of s's switchlet into the status of s
// and creates the missing SwitchInterfaces. It never fails the Switch, whose
// state follows the Lease; what was not taken over is in the DeviceReported
// condition. It returns when to look again, or 0.
func (r *SwitchReconciler) copySwitchletFacts(ctx context.Context, log logr.Logger, s *api.Switch, connected metav1.Condition) time.Duration {
	set := func(c metav1.Condition) {
		c.Type, c.ObservedGeneration, c.Message = api.SwitchConditionDeviceReported, s.Generation, truncateMessage(c.Message)
		meta.SetStatusCondition(&s.Status.Conditions, c)
	}
	sc, missing, err := switchletReport(ctx, r.Client, r.switchNamespace(), s)
	if err != nil {
		log.Error(err, "Reading the switchlet's report")
		return switchletFactsRetry
	}
	if missing != nil {
		set(*missing)
		return 0
	}
	if sc.Status.Device != nil {
		d := devicefacts.Device(*sc.Status.Device)
		s.Status.MACAddress, s.Status.SKU, s.Status.FirmwareVersion = d.MACAddress, d.SKU, d.FirmwareVersion
	}
	problems, retry := r.takeOverInterfaces(ctx, log, s, sc.Status.Interfaces)

	stale, observing := switchletStale(&connected)
	switch {
	case observing && meta.FindStatusCondition(s.Status.Conditions, api.SwitchConditionDeviceReported) != nil:
		// Known within a lease duration; do not flap meanwhile.
	case stale != nil:
		set(*stale)
	case len(problems) > 0:
		set(metav1.Condition{Status: metav1.ConditionFalse, Reason: factsReasonIncomplete, Message: "Not taken over from the switchlet's report: " + summarizeIDs(problems)})
	default:
		set(metav1.Condition{Status: metav1.ConditionTrue, Reason: factsReasonReported, Message: "The device facts are those the switchlet reports"})
	}
	return retry
}

// takeOverInterfaces sets the ports of s from the report and creates the
// SwitchInterfaces that do not exist. An empty list changes nothing.
func (r *SwitchReconciler) takeOverInterfaces(ctx context.Context, log logr.Logger, s *api.Switch, reported []api.SwitchConfigInterfaceStatus) (problems []string, retry time.Duration) {
	if len(reported) == 0 {
		return nil, 0
	}
	if len(reported) >= api.SwitchConfigMaxInterfaces {
		problems = append(problems, fmt.Sprintf("ports beyond the first %d, the most a report holds", api.SwitchConfigMaxInterfaces))
		reported = reported[:api.SwitchConfigMaxInterfaces]
	}
	list := &api.SwitchInterfaceList{}
	if err := r.List(ctx, list); err != nil {
		log.Error(err, "Listing SwitchInterfaces")
		return append(problems, "SwitchInterfaces: they could not be listed"), switchletFactsRetry
	}
	existing, count := map[string]*api.SwitchInterface{}, 0
	for n := range list.Items {
		i := &list.Items[n]
		existing[i.Name] = i
		if compileSourceSwitch(i) == s.Name {
			count++
		}
	}
	var ports []api.PortStatus
	created, more := 0, false
	for _, raw := range reported {
		iface, port, ok := reportedInterface(raw)
		if !ok {
			problems = append(problems, fmt.Sprintf("%.40q: not a port name", raw.Name))
			continue
		}
		if port.PhysicalPort {
			ports = append(ports, api.PortStatus{Name: port.Name})
		}
		name := switchInterfaceName(s.Name, iface.Name)
		if i, ok := existing[name]; ok {
			if !interfaceAdopted(i, s, iface) && !declaredInterface(i, s, iface) {
				problems = append(problems, fmt.Sprintf("%s: SwitchInterface %s exists for another switch or port, or is being deleted; it is left alone", port.Name, name))
			}
			continue
		}
		if count >= switchletMaxInterfaces {
			problems = append(problems, fmt.Sprintf("%s: the switch already has %d SwitchInterfaces; delete those of ports that no longer exist", port.Name, count))
			continue
		}
		if created >= switchletCreateBatch {
			more = true
			continue
		}
		count++
		created++
		switch err := r.EnsureInterface(ctx, log, s, iface); {
		case apierrors.IsNotFound(err):
			// Created before; the cache does not show it yet.
			more = true
		case err != nil:
			log.Error(err, "Creating the SwitchInterface of a reported port", "port", port.Name)
			problems = append(problems, fmt.Sprintf("%s: %v", port.Name, err))
			retry = switchletFactsRetry
		}
	}
	s.Status.Ports = ports
	if more {
		problems, retry = append(problems, "SwitchInterfaces that are still being created"), time.Second
	}
	return problems, retry
}

// reportedInterface checks one entry of a report. The handle is derived here, never reported.
func reportedInterface(raw api.SwitchConfigInterfaceStatus) (agent.Interface, api.SwitchConfigInterfaceStatus, bool) {
	port, ok := devicefacts.Interface(raw)
	if !ok {
		return agent.Interface{}, port, false
	}
	handle, err := agent.NativeNameToAbstractName(port.Name)
	if err != nil {
		return agent.Interface{}, port, false
	}
	admin, _ := agent.APIAdminStateToAgentDeviceStatus(port.AdminState)
	return agent.Interface{Name: handle, NativeName: port.Name, AdminStatus: admin}, port, true
}

// declaredInterface reports whether i is a SwitchInterface that somebody
// else than the manager declared for iface of s. It stays theirs.
func declaredInterface(i *api.SwitchInterface, s *api.Switch, iface agent.Interface) bool {
	return metav1.GetControllerOf(i) == nil && interfaceIdentity(i, s.Name, iface)
}

// observeSwitchlet copies what the switchlet of the switch of i reports about
// i into the status of i. It writes nothing to the switch: a managed admin
// state is part of the switch's SwitchConfig.
func (r *SwitchInterfaceReconciler) observeSwitchlet(ctx context.Context, i *api.SwitchInterface) (ctrl.Result, error) {
	original := i.DeepCopy()
	i.Status.AdminStateManaged = portAdminManaged(i)
	i.Status.AdminStateRequest = i.Annotations[interfaceAdminRequestAnnotation]
	i.Status.AdminStateDigest = interfaceAdminDigest(i)
	meta.SetStatusCondition(&i.Status.Conditions, adminPersistenceCondition(i))

	state, observed, err := r.observe(ctx, i)
	if err != nil {
		return ctrl.Result{}, err
	}
	if observed != nil {
		i.Status.State = state
		observed.Type, observed.ObservedGeneration = api.SwitchInterfaceConditionObserved, i.Generation
		meta.SetStatusCondition(&i.Status.Conditions, *observed)
	}
	if !reflect.DeepEqual(original.Status, i.Status) {
		if err := r.Status().Patch(ctx, i, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{})); err != nil {
			return ctrl.Result{}, fmt.Errorf("update SwitchInterface status: %w", err)
		}
	}
	return ctrl.Result{RequeueAfter: switchletInterfaceResync}, nil
}

// observe returns the state and the Observed condition of i, as
// observeReported does.
func (r *SwitchInterfaceReconciler) observe(ctx context.Context, i *api.SwitchInterface) (api.SwitchInterfaceState, *metav1.Condition, error) {
	name := compileSourceSwitch(i)
	if name == "" {
		return api.SwitchInterfaceStateFailed, &metav1.Condition{Status: metav1.ConditionFalse, Reason: factsReasonNoSwitch, Message: "spec.switchRef names no Switch"}, nil
	}
	s := &api.Switch{}
	if err := r.Get(ctx, client.ObjectKey{Name: name}, s); err != nil {
		if apierrors.IsNotFound(err) {
			return api.SwitchInterfaceStateFailed, &metav1.Condition{Status: metav1.ConditionFalse, Reason: factsReasonNoSwitch, Message: fmt.Sprintf("Switch %s does not exist", name)}, nil
		}
		return "", nil, err
	}
	if !s.UsesSwitchlet() {
		return api.SwitchInterfaceStateFailed, &metav1.Condition{Status: metav1.ConditionUnknown, Reason: reasonPushRemoved,
			Message: fmt.Sprintf("Switch %s is still set to push delivery, which was removed: nothing reports the port; see the condition %s of the Switch", name, api.SwitchConditionDeliverySupported)}, nil
	}
	sc, missing, err := switchletReport(ctx, r.Client, api.SwitchConfigNamespace, s)
	if err != nil {
		return "", nil, err
	}
	if sc == nil {
		return api.SwitchInterfaceStatePending, missing, nil
	}
	state, observed := observeReported(i, s, sc)
	return state, observed, nil
}

// observeReported sets the observed fields of i from the report of its
// switch and returns the state and the Observed condition of i, or no
// condition while both stay as they are.
func observeReported(i *api.SwitchInterface, s *api.Switch, sc *api.SwitchConfig) (api.SwitchInterfaceState, *metav1.Condition) {
	connected := meta.FindStatusCondition(s.Status.Conditions, api.SwitchConditionSwitchletConnected)
	stale, observing := switchletStale(connected)
	handle, err := agent.NativeNameToAbstractName(i.Spec.NativeName)
	if err != nil || !devicefacts.PortName(i.Spec.NativeName) || handle != i.Spec.Handle {
		return api.SwitchInterfaceStateFailed, &metav1.Condition{Status: metav1.ConditionFalse, Reason: factsReasonIdentity,
			Message: fmt.Sprintf("spec.handle %q and spec.nativeName %q do not name one port; the port Ethernet<n> has the handle eth<n/4>-<n%%4>", i.Spec.Handle, i.Spec.NativeName)}
	}
	var port *api.SwitchConfigInterfaceStatus
	for _, raw := range sc.Status.Interfaces {
		if raw.Name == i.Spec.NativeName {
			if p, ok := devicefacts.Interface(raw); ok {
				port = &p
			}
			break
		}
	}
	if port != nil {
		i.Status.AdminState, i.Status.OperationalState = port.AdminState, port.OperationalState
		i.Status.AliasName, i.Status.MacAddress, i.Status.Neighbor = port.AliasName, port.MACAddress, api.Neighbor{}
		if port.Neighbor != nil {
			i.Status.Neighbor = *port.Neighbor
		}
	}
	switch {
	case observing && meta.FindStatusCondition(i.Status.Conditions, api.SwitchInterfaceConditionObserved) != nil:
		return "", nil
	case stale != nil && (observing || connected.Status == metav1.ConditionUnknown || connected.Reason == switchletReasonNeverRenewed):
		return api.SwitchInterfaceStatePending, stale
	case stale != nil:
		return api.SwitchInterfaceStateFailed, stale
	case port == nil:
		// Not Down: the switch says nothing about it.
		i.Status.AdminState, i.Status.OperationalState, i.Status.Neighbor = api.AdminStateUnknown, api.OperationStateUnknown, api.Neighbor{}
		return api.SwitchInterfaceStateFailed, &metav1.Condition{Status: metav1.ConditionFalse, Reason: factsReasonPortMissing,
			Message: fmt.Sprintf("The switchlet of %s does not report a port %s. The SwitchInterface is kept; delete it if the port is gone", s.Name, i.Spec.NativeName)}
	}
	return api.SwitchInterfaceStateReady, &metav1.Condition{Status: metav1.ConditionTrue, Reason: factsReasonReported, Message: "The observed states are those the switchlet reports"}
}

// enqueueInterfaces adds the SwitchInterfaces of a switch whose port keep
// accepts; nil accepts all.
func (r *SwitchInterfaceReconciler) enqueueInterfaces(ctx context.Context, switchName string, keep map[string]bool, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	list := &api.SwitchInterfaceList{}
	if err := r.List(ctx, list); err != nil {
		return
	}
	for n := range list.Items {
		i := &list.Items[n]
		if compileSourceSwitch(i) == switchName && (keep == nil || keep[i.Spec.NativeName]) {
			q.Add(reconcile.Request{NamespacedName: client.ObjectKeyFromObject(i)})
		}
	}
}

// enqueueReportedInterfaces maps a report to the SwitchInterfaces of the ports
// it changes, so that one flapping port does not reconcile all of them.
func (r *SwitchInterfaceReconciler) enqueueReportedInterfaces() handler.EventHandler {
	all := func(ctx context.Context, obj client.Object, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
		if obj.GetNamespace() == api.SwitchConfigNamespace {
			r.enqueueInterfaces(ctx, obj.GetName(), nil, q)
		}
	}
	return handler.Funcs{
		CreateFunc: func(ctx context.Context, e event.CreateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			all(ctx, e.Object, q)
		},
		DeleteFunc: func(ctx context.Context, e event.DeleteEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			all(ctx, e.Object, q)
		},
		UpdateFunc: func(ctx context.Context, e event.UpdateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			before, ok1 := e.ObjectOld.(*api.SwitchConfig)
			after, ok2 := e.ObjectNew.(*api.SwitchConfig)
			if !ok1 || !ok2 || !switchletFactsChanged.Update(e) {
				return
			}
			first := before.Status.Device == nil && len(before.Status.Interfaces) == 0
			if first || before.UID != after.UID || !reflect.DeepEqual(before.OwnerReferences, after.OwnerReferences) {
				all(ctx, after, q)
				return
			}
			if changed := changedPorts(before.Status.Interfaces, after.Status.Interfaces); len(changed) > 0 && after.Namespace == api.SwitchConfigNamespace {
				r.enqueueInterfaces(ctx, after.Name, changed, q)
			}
		},
	}
}

func changedPorts(before, after []api.SwitchConfigInterfaceStatus) map[string]bool {
	old, changed := map[string]api.SwitchConfigInterfaceStatus{}, map[string]bool{}
	for _, i := range before {
		old[i.Name] = i
		changed[i.Name] = true
	}
	for _, i := range after {
		o, known := old[i.Name]
		changed[i.Name] = !known || !reflect.DeepEqual(o, i)
	}
	return changed
}

// enqueueSwitchletInterfaces maps a Switch whose switchlet connected or
// stopped, or whose delivery changed, to its SwitchInterfaces.
func (r *SwitchInterfaceReconciler) enqueueSwitchletInterfaces() handler.EventHandler {
	key := func(s *api.Switch) string {
		c := meta.FindStatusCondition(s.Status.Conditions, api.SwitchConditionSwitchletConnected)
		if c == nil {
			return string(s.Spec.ConfigDelivery)
		}
		return strings.Join([]string{string(s.Spec.ConfigDelivery), string(c.Status), c.Reason}, "/")
	}
	return handler.Funcs{UpdateFunc: func(ctx context.Context, e event.UpdateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
		before, ok1 := e.ObjectOld.(*api.Switch)
		after, ok2 := e.ObjectNew.(*api.Switch)
		if ok1 && ok2 && key(before) != key(after) {
			r.enqueueInterfaces(ctx, after.Name, nil, q)
		}
	}}
}
