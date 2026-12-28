// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	switchutil "github.com/kubermatic-labs/sonic-operator/internal/switch_util"
)

const (
	reasonPushDeprecated = "PushDeprecated"
	reasonPushStopped    = "PushStopped"
)

// declareDelivery returns the delivery to write into spec.configDelivery of a
// Switch that does not set it.
//
// The default is not a default of the CRD on purpose. kube-apiserver applies
// a CRD default to stored objects on every read, and earlier releases stored
// nothing for the push default: a Switch configured by push would read as
// Switchlet, and the manager would stop configuring it without a word. So the
// manager writes the value once, and tells a new Switch from an existing one
// by what every release leaves on a Switch in its first reconcile: its
// finalizer and status.state. Both are checked, because a replace of the
// object drops the finalizer but not the status.
func declareDelivery(s *api.Switch) api.ConfigDelivery {
	switch {
	case s.Status.ConfigDelivery != "":
		// The field was removed, for example by kubectl replace.
		return s.Status.ConfigDelivery
	case controllerutil.ContainsFinalizer(s, api.SwitchFinalizer) || s.Status.State != "":
		return api.ConfigDeliveryPush
	default:
		return api.ConfigDeliverySwitchlet
	}
}

// ensureDeclared adds the finalizer and, if it is not set, configDelivery,
// both in one write: a Switch never has the finalizer without a declared
// delivery, which would make it look like one of an earlier release.
func (r *SwitchReconciler) ensureDeclared(ctx context.Context, log logr.Logger, s *api.Switch) (bool, error) {
	declare := switchutil.SwitchletDeliveryEnabled() && s.Spec.ConfigDelivery == ""
	if !declare && controllerutil.ContainsFinalizer(s, api.SwitchFinalizer) {
		return false, nil
	}
	before := s.DeepCopy()
	if declare {
		s.Spec.ConfigDelivery = declareDelivery(s)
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

// setDeliveryStatus records how the manager delivers to the Switch, and warns
// about push delivery. The event and the log line come once per change and
// manager start; the condition stays.
func (r *SwitchReconciler) setDeliveryStatus(log logr.Logger, s *api.Switch) {
	previous := s.Status.ConfigDelivery
	if c := meta.FindStatusCondition(s.Status.Conditions, api.SwitchConditionSwitchletConnected); previous == "" && c != nil && c.Reason == switchletReasonDeliveryDisabled {
		previous = api.ConfigDeliveryPush
	}
	s.Status.ConfigDelivery = api.ConfigDeliveryPush
	if switchutil.DeliveredBySwitchlet(s) {
		s.Status.ConfigDelivery = api.ConfigDeliverySwitchlet
	}
	if s.Status.ConfigDelivery == api.ConfigDeliverySwitchlet {
		r.pushWarned.Delete(s.UID)
		meta.RemoveStatusCondition(&s.Status.Conditions, api.SwitchConditionDeliverySupported)
		if previous == api.ConfigDeliveryPush {
			r.warn(log, s, reasonPushStopped, "The manager no longer delivers to this switch by push, because spec.configDelivery is Switchlet. The switch gets no configuration until it runs a switchlet, which is installed by reinstalling the switch: see docs/usage/switchlet-migration.md")
		}
		return
	}
	message := fmt.Sprintf("Push delivery is deprecated and removed in the next release, which refuses this switch until it is moved: reinstall it with spec.configDelivery Switchlet, see docs/usage/switchlet-migration.md, and check it with kubectl sonic reprovision check %s", s.Name)
	meta.SetStatusCondition(&s.Status.Conditions, metav1.Condition{
		Type: api.SwitchConditionDeliverySupported, Status: metav1.ConditionTrue,
		Reason: reasonPushDeprecated, ObservedGeneration: s.Generation, Message: message,
	})
	if _, warned := r.pushWarned.LoadOrStore(s.UID, true); !warned {
		r.warn(log, s, reasonPushDeprecated, message)
	}
}

func (r *SwitchReconciler) warn(log logr.Logger, s *api.Switch, reason, message string) {
	log.Info("WARNING: "+message, "reason", reason)
	if r.Recorder != nil {
		r.Recorder.Eventf(s, nil, corev1.EventTypeWarning, reason, "ConfigDelivery", "%s", message)
	}
}
