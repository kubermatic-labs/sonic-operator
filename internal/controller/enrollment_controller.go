// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/enrollment"
)

const (
	windowReasonOpened          = "Opened"
	windowReasonExpired         = "Expired"
	windowReasonMissingIdentity = enrollment.ReasonMissingIdentity
	conflictReasonNewWindow     = "NewWindow"
)

// EnrollmentReconciler opens a provisioning window whenever a Switch's
// spec.provisioningGeneration or spec.enrollment.reopenWindow changes, and
// closes it after Window. Opening a window invalidates every join token of
// earlier windows. Join tokens themselves are issued by the provisioning
// server when the switch fetches its ZTP script. The reconciler writes no
// device configuration and never approves certificates.
type EnrollmentReconciler struct {
	client.Client
	// APIReader reads join token Secrets uncached.
	APIReader client.Reader
	// Namespace holds the join token Secrets. Defaults to enrollment.DefaultNamespace.
	Namespace string
	// Window is how long a provisioning window stays open. Defaults to
	// enrollment.DefaultWindow.
	Window time.Duration
	// Recorder emits events on Switches. Optional.
	Recorder events.EventRecorder
	// Now overrides the clock in tests.
	Now func() time.Time
}

// Join token Secrets of earlier windows are deleted in their namespace only,
// by the Role in config/enrollment.
// +kubebuilder:rbac:groups=sonic.k8c.io,resources=switches,verbs=get;list;watch
// +kubebuilder:rbac:groups=sonic.k8c.io,resources=switches/status,verbs=get;update;patch
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch

func (r *EnrollmentReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *EnrollmentReconciler) namespace() string {
	if r.Namespace == "" {
		return enrollment.DefaultNamespace
	}
	return r.Namespace
}

func (r *EnrollmentReconciler) window() time.Duration {
	if r.Window <= 0 {
		return enrollment.DefaultWindow
	}
	return r.Window
}

func (r *EnrollmentReconciler) reader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

func (r *EnrollmentReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	sw := &api.Switch{}
	if err := r.Get(ctx, req.NamespacedName, sw); err != nil {
		// The join token Secret is garbage collected with the Switch.
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !sw.DeletionTimestamp.IsZero() || sw.Spec.ProvisioningGeneration <= 0 {
		return ctrl.Result{}, nil
	}
	now := r.now()

	if !enrollment.WindowCurrent(sw) {
		return r.openWindow(ctx, sw, now)
	}

	expires := sw.Status.Enrollment.WindowExpiresAt.Time
	cond := metav1.Condition{
		Type: api.SwitchConditionProvisioningWindowOpen, Status: metav1.ConditionTrue, Reason: windowReasonOpened,
		ObservedGeneration: sw.Generation,
		Message:            fmt.Sprintf("Provisioning generation %d can enroll until %s", sw.Spec.ProvisioningGeneration, expires.UTC().Format(time.RFC3339)),
	}
	result := ctrl.Result{RequeueAfter: expires.Sub(now) + time.Second}
	if !now.Before(expires) {
		cond.Status, cond.Reason, result = metav1.ConditionFalse, windowReasonExpired, ctrl.Result{}
		cond.Message = fmt.Sprintf("The provisioning window closed at %s. Set spec.enrollment.reopenWindow to a new value to re-enroll with the same identity, or bump spec.provisioningGeneration to replace it", expires.UTC().Format(time.RFC3339))
	}
	if err := r.setConditions(ctx, sw, nil, cond); err != nil {
		return ctrl.Result{}, err
	}
	return result, nil
}

func (r *EnrollmentReconciler) openWindow(ctx context.Context, sw *api.Switch, now time.Time) (ctrl.Result, error) {
	log := logf.FromContext(ctx)
	if sw.Spec.SerialNumber == "" || sw.Spec.MacAddress == "" {
		return ctrl.Result{}, r.setConditions(ctx, sw, nil, metav1.Condition{
			Type: api.SwitchConditionProvisioningWindowOpen, Status: metav1.ConditionFalse, Reason: windowReasonMissingIdentity,
			ObservedGeneration: sw.Generation,
			Message:            "Enrollment binds the join token to the switch's serial number and MAC address; set spec.serialNumber and spec.macAddress",
		})
	}
	if _, err := enrollment.NormalizeMAC(sw.Spec.MacAddress); err != nil {
		return ctrl.Result{}, r.setConditions(ctx, sw, nil, metav1.Condition{
			Type: api.SwitchConditionProvisioningWindowOpen, Status: metav1.ConditionFalse, Reason: windowReasonMissingIdentity,
			ObservedGeneration: sw.Generation,
			Message:            fmt.Sprintf("spec.macAddress is not a MAC address: %v", err),
		})
	}

	// metav1.Time is serialized in whole seconds.
	opened := now.Truncate(time.Second)
	expires := opened.Add(r.window())
	st := &api.SwitchEnrollmentStatus{
		ProvisioningGeneration: sw.Spec.ProvisioningGeneration,
		ReopenWindow:           enrollment.ReopenWindow(sw),
		WindowOpenedAt:         &metav1.Time{Time: opened},
		WindowExpiresAt:        &metav1.Time{Time: expires},
	}
	err := r.setConditions(ctx, sw, st,
		metav1.Condition{
			Type: api.SwitchConditionProvisioningWindowOpen, Status: metav1.ConditionTrue, Reason: windowReasonOpened,
			ObservedGeneration: sw.Generation,
			Message:            fmt.Sprintf("Provisioning generation %d can enroll until %s", sw.Spec.ProvisioningGeneration, expires.UTC().Format(time.RFC3339)),
		},
		metav1.Condition{
			Type: api.SwitchConditionEnrollmentConflict, Status: metav1.ConditionFalse, Reason: conflictReasonNewWindow,
			ObservedGeneration: sw.Generation,
			Message:            "No join token of the current provisioning window was redeemed twice",
		})
	if err != nil {
		return ctrl.Result{}, err
	}
	// Tokens of earlier windows are already useless because they are bound
	// to their window; deleting them removes even their hashes.
	if err := r.deleteStaleToken(ctx, sw); err != nil {
		return ctrl.Result{}, err
	}
	log.Info("Opened provisioning window", "provisioningGeneration", sw.Spec.ProvisioningGeneration, "expires", expires)
	if r.Recorder != nil {
		r.Recorder.Eventf(sw, nil, corev1.EventTypeNormal, "ProvisioningWindowOpened", "OpenProvisioningWindow",
			"Provisioning generation %d can fetch and redeem a join token until %s", sw.Spec.ProvisioningGeneration, expires.UTC().Format(time.RFC3339))
	}
	return ctrl.Result{RequeueAfter: r.window() + time.Second}, nil
}

func (r *EnrollmentReconciler) deleteStaleToken(ctx context.Context, sw *api.Switch) error {
	secret := &corev1.Secret{}
	if err := r.reader().Get(ctx, client.ObjectKey{Namespace: r.namespace(), Name: sw.Name}, secret); err != nil {
		return client.IgnoreNotFound(err)
	}
	if !enrollment.IsTokenSecret(secret, sw) {
		// Never delete a Secret this controller did not create.
		return fmt.Errorf("secret %s/%s exists but is not a join token of switch %q", secret.Namespace, secret.Name, sw.Name)
	}
	if enrollment.TokenSecretWindow(secret) == enrollment.WindowKey(sw) {
		return nil
	}
	err := r.Delete(ctx, secret, client.Preconditions{UID: &secret.UID, ResourceVersion: &secret.ResourceVersion})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

// setConditions sets the enrollment status (when st is not nil) and the
// given conditions, with an optimistic lock so that the provisioning
// server's concurrent writes are not lost.
func (r *EnrollmentReconciler) setConditions(ctx context.Context, sw *api.Switch, st *api.SwitchEnrollmentStatus, conds ...metav1.Condition) error {
	original := sw.DeepCopy()
	if st != nil {
		sw.Status.Enrollment = st
	}
	for _, c := range conds {
		meta.SetStatusCondition(&sw.Status.Conditions, c)
	}
	if equalStatus(original, sw) {
		return nil
	}
	return r.Status().Patch(ctx, sw, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{}))
}

func equalStatus(a, b *api.Switch) bool {
	pa, err := client.MergeFrom(a).Data(b)
	return err == nil && string(pa) == "{}"
}

// SetupWithManager sets up the controller with the Manager.
func (r *EnrollmentReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		// Spec changes open windows; expiry is driven by RequeueAfter.
		For(&api.Switch{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Named("enrollment").
		Complete(r)
}
