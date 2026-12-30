// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"slices"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

// vlanDelivery is how the SwitchVLANs of one switch reach it, as far as the
// intent layer needs it: whether a port that leaves a SwitchVLAN leaves the
// switch, and what proves that it did.
type vlanDelivery struct {
	// removes: the switch takes out the members that the operator added.
	removes bool
	// config is the SwitchConfig of the switch, whose status holds the
	// switchlet's report, or nil when there is none.
	config *api.SwitchConfig
	// paused: the Switch has spec.paused. Only messages use it: a generation
	// that was written before the pause has no Held condition.
	paused bool
}

// vlanDelivery returns the delivery of the switch named name. A switch that
// does not exist removes nothing.
func (c *IntentCompiler) vlanDelivery(ctx context.Context, name string) (vlanDelivery, error) {
	sw := &api.Switch{}
	if err := c.reader().Get(ctx, client.ObjectKey{Name: name}, sw); err != nil {
		return vlanDelivery{}, client.IgnoreNotFound(err)
	}
	sc := &api.SwitchConfig{}
	if err := c.reader().Get(ctx, client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: sw.ObjectName()}, sc); err != nil {
		if !apierrors.IsNotFound(err) {
			return vlanDelivery{}, err
		}
		sc = nil
	}
	return vlanDelivery{removes: switchletCapable(sc, api.SwitchConfigCapabilityVLANOwnership), config: sc, paused: sw.Spec.Paused}, nil
}

// vlanWritePath names, in messages, what cannot remove a member (!removes).
const vlanWritePath = "the switch's switchlet, which does not report that it removes VLAN members,"

// vlanDeliveries returns the delivery of each of the switches.
func (c *IntentCompiler) vlanDeliveries(ctx context.Context, switches []string) (map[string]vlanDelivery, error) {
	out := map[string]vlanDelivery{}
	for _, sw := range switches {
		d, err := c.vlanDelivery(ctx, sw)
		if err != nil {
			return nil, err
		}
		out[sw] = d
	}
	return out, nil
}

// policy is the reconcile policy of the produced SwitchVLANs.
func (d vlanDelivery) policy() api.VLANReconcilePolicy {
	if d.removes {
		return api.VLANReconcilePolicyOwned
	}
	return api.VLANReconcilePolicyAdditive
}

// memberGone reports whether the port is proven to be off the switch's VLAN:
// the SwitchVLAN does not list it, the switchlet applied that generation of
// it, and its report of the applied generation shows the VLAN without the
// port. Anything unknown proves nothing.
func (d vlanDelivery) memberGone(v *api.SwitchVLAN, port string) bool {
	if v == nil || !v.DeletionTimestamp.IsZero() || slices.ContainsFunc(v.Spec.Members, func(m api.SwitchVLANMember) bool { return m.InterfaceName == port }) {
		return false
	}
	applied := vlanApplied(v)
	members, reported := d.reported(v)
	return applied && reported && !slices.Contains(members, port)
}

// vlanApplied reports whether the switchlet applied the current generation of
// a SwitchVLAN. A hold of the next SwitchConfig sets Compiled to False, but
// does not undo that.
func vlanApplied(v *api.SwitchVLAN) bool {
	c := meta.FindStatusCondition(v.Status.Conditions, ConditionApplied)
	return c != nil && c.ObservedGeneration == v.Generation && c.Status == metav1.ConditionTrue &&
		(meta.IsStatusConditionTrue(v.Status.Conditions, ConditionCompiled) || heldBack(v) != "")
}

// reported returns the members that the switchlet read back for v, and
// whether they are evidence for now: the report is of the current generation
// of the SwitchConfig, which is the applied one, and that generation manages
// the VLAN for exactly this SwitchVLAN. The report is the switch's input: any
// doubt means that nothing is known.
func (d vlanDelivery) reported(v *api.SwitchVLAN) (members []string, ok bool) {
	sc := d.config
	if sc == nil || !sc.DeletionTimestamp.IsZero() || sc.Generation <= 0 || sc.Status.AppliedGeneration != sc.Generation || sc.Status.VLANs == nil || sc.Status.VLANs.Generation != sc.Generation {
		return nil, false
	}
	if !slices.ContainsFunc(sc.Spec.VLANs, func(c api.SwitchConfigVLAN) bool {
		return c.ID == v.Spec.VLANID && v.UID != "" && c.OwnerID == string(v.UID)
	}) {
		return nil, false
	}
	for _, item := range sc.Status.VLANs.Items {
		if item.ID != v.Spec.VLANID {
			continue
		}
		ok = true
		for _, m := range item.Members {
			members = append(members, m.InterfaceName)
		}
	}
	return members, ok
}

// drainState reports how far the switchlet is with the current generation of a
// SwitchVLAN: done once it applied it and reported the VLAN, failed when the
// SwitchConfig compiler left this SwitchVLAN out, which waiting does not
// change. Only that ends the wait (Held is False). While the whole
// SwitchConfig is held back, for whatever reason, Compiled can be False as
// well, but that says nothing about the SwitchVLAN: the drain goes on once the
// hold ends. Anything unknown is pending too; intentDrainTimeout bounds every
// wait.
func (d vlanDelivery) drainState(v *api.SwitchVLAN) vlanDrain {
	if c := vlanHeld(v); c != nil && c.Status == metav1.ConditionFalse {
		return drainFailed
	}
	if vlanApplied(v) {
		if _, reported := d.reported(v); reported {
			return drainDone
		}
	}
	return drainPending
}

// waitCause says, for messages, why the SwitchVLAN does not reach the switch
// for now, or "".
func (d vlanDelivery) waitCause(v *api.SwitchVLAN) string {
	if why := heldBack(v); why != "" {
		return "the SwitchConfig of the switch is held back: " + why
	}
	if d.paused {
		return "the Switch is paused, spec.paused: its switchlet starts no new generation"
	}
	return ""
}

// switchletVLANsChanged passes the SwitchConfig updates that can prove that
// a port left a VLAN, or change whether the switchlet removes members.
var switchletVLANsChanged = predicate.Funcs{
	UpdateFunc: func(e event.UpdateEvent) bool {
		o, ok1 := e.ObjectOld.(*api.SwitchConfig)
		n, ok2 := e.ObjectNew.(*api.SwitchConfig)
		return ok1 && ok2 && n.Namespace == api.SwitchConfigNamespace &&
			(!equality.Semantic.DeepEqual(o.Status.VLANs, n.Status.VLANs) || n.Status.VLANs != nil && o.Status.AppliedGeneration != n.Status.AppliedGeneration ||
				switchletCapable(o, api.SwitchConfigCapabilityVLANOwnership) != switchletCapable(n, api.SwitchConfigCapabilityVLANOwnership))
	},
	CreateFunc:  func(event.CreateEvent) bool { return false },
	DeleteFunc:  func(event.DeleteEvent) bool { return false },
	GenericFunc: func(event.GenericEvent) bool { return false },
}

// subnetsOfSwitchConfig enqueues the Subnets that record a switch's VLAN.
func (c *IntentCompiler) subnetsOfSwitchConfig() handler.EventHandler {
	return handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []reconcile.Request {
		list := &api.SubnetList{}
		if err := c.List(ctx, list); err != nil {
			return nil
		}
		var reqs []reconcile.Request
		for i := range list.Items {
			if _, ok := recordedVLANMembers(&list.Items[i])[api.SwitchOfObject(obj)]; ok {
				reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&list.Items[i])})
			}
		}
		return reqs
	})
}
