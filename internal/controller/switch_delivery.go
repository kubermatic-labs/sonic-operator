// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

// What earlier releases left behind that delivered configuration by push:
// Switches that are still set to it, and finalizers on their objects.

const (
	networkRecoveryFinalizer = "sonic.k8c.io/network-recovery"
	vlanAuthorityFinalizer   = "sonic.k8c.io/vlan-authority"

	// reasonPushRemoved: the Switch is still set to push delivery, so the
	// manager does not configure it.
	reasonPushRemoved = "PushRemoved"
	// networkReasonSwitchletRecoveryPending and
	// vlanReasonSwitchletAuthorityPending: the object carries a finalizer of
	// push delivery that only an operator can release.
	networkReasonSwitchletRecoveryPending = "SwitchletRecoveryPending"
	vlanReasonSwitchletAuthorityPending   = "SwitchletAuthorityPending"
)

// ensureDeclared adds the finalizer and, on a Switch without it,
// configDelivery, both in one write: a Switch never has the finalizer without
// a declared delivery, which would make it look like one of an earlier
// release (see api.Switch.ManagedByPush).
//
// The value is not a default of the CRD on purpose. kube-apiserver applies a
// CRD default to stored objects on every read, and a Switch that an earlier
// release configured by push has no value stored: it would read as Switchlet.
func (r *SwitchReconciler) ensureDeclared(ctx context.Context, log logr.Logger, s *api.Switch) (bool, error) {
	declare := s.Spec.ConfigDelivery == "" && !s.ManagedByPush()
	if !declare && controllerutil.ContainsFinalizer(s, api.SwitchFinalizer) {
		return false, nil
	}
	before := s.DeepCopy()
	if declare {
		s.Spec.ConfigDelivery = api.ConfigDeliverySwitchlet
	}
	controllerutil.AddFinalizer(s, api.SwitchFinalizer)
	// The decision rests on the finalizer, the status and the empty field as
	// they were read.
	if err := r.Patch(ctx, s, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
		return false, err
	}
	if declare {
		log.Info("spec.configDelivery was not set; the manager set it", "configDelivery", s.Spec.ConfigDelivery)
	}
	return true, nil
}

func pushRemovedMessage(s *api.Switch) string {
	set := "spec.configDelivery is Push"
	if s.Spec.ConfigDelivery == "" {
		set = "spec.configDelivery is not set, and an earlier release configured the switch by push"
	}
	return fmt.Sprintf("Push delivery was removed: %s. The manager does not configure this switch; the switch keeps the configuration it has. "+
		"Reinstall it with spec.configDelivery Switchlet, see docs/usage/switchlet-migration.md", set)
}

// refusePush reports a Switch that is still set to push delivery. The event
// and the log line come once per manager start; the condition stays.
func (r *SwitchReconciler) refusePush(log logr.Logger, s *api.Switch) {
	message := pushRemovedMessage(s)
	s.Status.State = api.SwitchStateFailed
	meta.RemoveStatusCondition(&s.Status.Conditions, api.SwitchConditionSwitchletConnected)
	meta.RemoveStatusCondition(&s.Status.Conditions, api.SwitchConditionDeviceReported)
	meta.SetStatusCondition(&s.Status.Conditions, metav1.Condition{
		Type: api.SwitchConditionDeliverySupported, Status: metav1.ConditionFalse,
		Reason: reasonPushRemoved, ObservedGeneration: s.Generation, Message: message,
	})
	if _, warned := r.pushWarned.LoadOrStore(s.UID, true); warned {
		return
	}
	log.Error(errors.New(message), "WARNING: the switch is not configured", "reason", reasonPushRemoved)
	if r.Recorder != nil {
		r.Recorder.Eventf(s, nil, corev1.EventTypeWarning, reasonPushRemoved, "ConfigDelivery", "%s", message)
	}
}

// reportPushFinalizers reports on each of sources that carries a finalizer of
// push delivery why it stays and how to release it. The finalizer says that a
// change recorded on the object may still be pending in a journal of the
// switch, and only the switch knows. exists says whether the Switch does.
func (r *SwitchConfigReconciler) reportPushFinalizers(ctx context.Context, switchName string, exists bool, sources []compileSource) error {
	var errs []error
	for _, s := range sources {
		obj := s.Obj
		if !holdsPushFinalizer(obj) {
			continue
		}
		finalizer, reason := networkRecoveryFinalizer, networkReasonSwitchletRecoveryPending
		what := "an operation that the manager of an earlier release recorded on this object may still be pending in the network journal of the switch"
		if _, ok := obj.(*api.SwitchVLAN); ok {
			finalizer, reason = vlanAuthorityFinalizer, vlanReasonSwitchletAuthorityPending
			what = "the manager of an earlier release took ownership of the whole VLAN, which the VLAN journal of the switch records"
		}
		release := fmt.Sprintf("Reinstall the switch, which clears its journals, and then remove the finalizer with kubectl sonic reprovision finalizers %s", switchName)
		if !exists {
			release = fmt.Sprintf("Switch %s does not exist: if the switch was reinstalled or is gone, remove the finalizer from this object by hand (kubectl edit)", switchName)
		}
		c := metav1.Condition{
			Status: metav1.ConditionUnknown, Reason: reason, ObservedGeneration: obj.GetGeneration(),
			Message: truncateMessage(fmt.Sprintf("The finalizer %s stays, also when the object is deleted: %s. %s", finalizer, what, release)),
		}
		original := obj.DeepCopyObject().(client.Object)
		types := []string{conditionReady, conditionSynced}
		switch o := obj.(type) {
		case *api.SwitchVLAN:
			o.Status.ObservedGeneration, o.Status.Exists, o.Status.Members = o.Generation, nil, nil
			o.Status.RuntimeVerified, o.Status.PersistenceVerified = false, false
		case *api.SwitchManagement, *api.SwitchSystem:
			// Push never set the finalizer on them.
		default:
			types = append(types, conditionConfigurationReady, conditionRuntimeReady, conditionPersistenceReady)
			_, st, _ := networkFields(obj)
			*st = api.NetworkResourceStatus{ObservedGeneration: obj.GetGeneration(), Conditions: st.Conditions}
		}
		for _, t := range types {
			c.Type = t
			meta.SetStatusCondition(readyConditions(obj), c)
		}
		if equality.Semantic.DeepEqual(original, obj) {
			continue
		}
		if err := r.Status().Patch(ctx, obj, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{})); err != nil {
			errs = append(errs, client.IgnoreNotFound(fmt.Errorf("report the finalizer of %T %s: %w", obj, obj.GetName(), err)))
		}
	}
	return errors.Join(errs...)
}
