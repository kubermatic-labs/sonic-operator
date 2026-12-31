// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"

	"github.com/go-logr/logr"
	"github.com/ironcore-dev/controller-utils/clientutils"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	networkingv1alpha1 "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

// SwitchInterfaceReconciler reconciles a SwitchInterface object
type SwitchInterfaceReconciler struct {
	client.Client
	Scheme *runtime.Scheme
}

// interfaceReasonAdminDelivered: the managed admin state is written with the
// switch's SwitchConfig generation.
const interfaceReasonAdminDelivered = "DeliveredThroughSwitchConfig"

// +kubebuilder:rbac:groups=sonic.k8c.io,resources=switchinterfaces,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=sonic.k8c.io,resources=switchinterfaces/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=sonic.k8c.io,resources=switchinterfaces/finalizers,verbs=update

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
func (r *SwitchInterfaceReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)
	i := &networkingv1alpha1.SwitchInterface{}
	if err := r.Get(ctx, req.NamespacedName, i); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	return r.reconileExists(ctx, log, i)
}

func (r *SwitchInterfaceReconciler) reconileExists(ctx context.Context, log logr.Logger, i *networkingv1alpha1.SwitchInterface) (ctrl.Result, error) {
	if !i.DeletionTimestamp.IsZero() {
		return r.delete(ctx, log, i)
	}
	return r.reconcile(ctx, log, i)
}

func (r *SwitchInterfaceReconciler) delete(ctx context.Context, log logr.Logger, i *networkingv1alpha1.SwitchInterface) (ctrl.Result, error) {
	log.Info("Deleting SwitchInterface")

	// TODO: do cleanup

	if _, err := clientutils.PatchEnsureNoFinalizer(ctx, r.Client, i, networkingv1alpha1.SwitchFinalizer); err != nil {
		return ctrl.Result{}, err
	}

	log.Info("Deleted SwitchInterface")
	return ctrl.Result{}, nil
}

func (r *SwitchInterfaceReconciler) reconcile(ctx context.Context, log logr.Logger, i *networkingv1alpha1.SwitchInterface) (ctrl.Result, error) {
	log.Info("Reconciling SwitchInterface")

	if modified, err := clientutils.PatchEnsureFinalizer(ctx, r.Client, i, networkingv1alpha1.SwitchFinalizer); err != nil || modified {
		return ctrl.Result{}, err
	}
	return r.observeSwitchlet(ctx, i)
}

// adminPersistenceCondition is AdminPersistenceReady: the admin state is only
// observed, or written with the SwitchConfig generation.
func adminPersistenceCondition(i *networkingv1alpha1.SwitchInterface) metav1.Condition {
	condition := metav1.Condition{Type: "AdminPersistenceReady", ObservedGeneration: i.Generation}
	if !i.Status.AdminStateManaged {
		condition.Status, condition.Reason = metav1.ConditionFalse, "WritesDisabled"
		condition.Message = "The admin state is only observed: the annotation " + interfaceManageAdminAnnotation + " is not true"
		if portAdminRequested(i) {
			condition.Message = "The admin state is only observed: managementPolicy is Observe, so the annotation " + interfaceManageAdminAnnotation +
				" has no effect and the port keeps the admin state it has. For the operator to set spec.adminState, check its value and set managementPolicy to Manage; otherwise remove the annotation"
		}
		return condition
	}
	condition.Status, condition.Reason = metav1.ConditionUnknown, interfaceReasonAdminDelivered
	condition.Message = "The admin state is written, verified and saved with the switch's SwitchConfig generation; see status.portConfiguration and the Applied condition"
	return condition
}

// SetupWithManager sets up the controller with the Manager.
func (r *SwitchInterfaceReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&networkingv1alpha1.SwitchInterface{}).
		Named("switchinterface").
		Watches(&networkingv1alpha1.SwitchConfig{}, r.enqueueReportedInterfaces()).
		Watches(&networkingv1alpha1.Switch{}, r.enqueueSwitchletInterfaces()).
		Complete(r)
}
