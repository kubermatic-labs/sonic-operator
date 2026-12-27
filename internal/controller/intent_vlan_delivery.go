// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"slices"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	switchutil "github.com/kubermatic-labs/sonic-operator/internal/switch_util"
)

// vlanDelivery is how the SwitchVLANs of one switch reach it, as far as the
// intent layer needs it: whether a port that leaves a SwitchVLAN leaves the
// switch, and what proves that it did.
type vlanDelivery struct {
	// removes: the switch takes out the members that the operator added.
	removes bool
	// switchlet: the proof is the switchlet's report in config, its
	// SwitchConfig (nil when there is none). Otherwise it is the observation
	// in the SwitchVLAN's status.
	switchlet bool
	config    *api.SwitchConfig
}

// vlanDelivery returns the delivery of the switch named name. A switch that
// does not exist is treated as one with push delivery.
func (c *IntentCompiler) vlanDelivery(ctx context.Context, name string) (vlanDelivery, error) {
	push := vlanDelivery{removes: c.DeliverThroughSwitchConfig}
	if !switchutil.SwitchletDeliveryEnabled() {
		return push, nil
	}
	sw := &api.Switch{}
	if err := c.reader().Get(ctx, client.ObjectKey{Name: name}, sw); err != nil {
		return push, client.IgnoreNotFound(err)
	}
	if !switchutil.DeliveredBySwitchlet(sw) {
		return push, nil
	}
	sc := &api.SwitchConfig{}
	if err := c.reader().Get(ctx, client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: name}, sc); err != nil {
		if !apierrors.IsNotFound(err) {
			return vlanDelivery{}, err
		}
		sc = nil
	}
	return vlanDelivery{removes: switchletCapable(sc, api.SwitchConfigCapabilityVLANOwnership), switchlet: true, config: sc}, nil
}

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

// writePath names, in messages, what cannot remove a member (!removes).
func (d vlanDelivery) writePath() string {
	if d.switchlet {
		return "the switch's switchlet, which does not report that it removes VLAN members,"
	}
	return "the per-kind VLAN write path"
}

// memberGone reports whether the port is proven to be off the switch's VLAN.
func (d vlanDelivery) memberGone(v *api.SwitchVLAN, port string) bool {
	if !d.switchlet {
		return memberGone(v, port)
	}
	if v == nil || !v.DeletionTimestamp.IsZero() || slices.ContainsFunc(v.Spec.Members, func(m api.SwitchVLANMember) bool { return m.InterfaceName == port }) {
		return false
	}
	applied, _, _ := vlanDeliveryState(v)
	members, reported := d.reported(v)
	return applied && reported && !slices.Contains(members, port)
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

// drainState is vlanDrainState for the switch's delivery.
func (d vlanDelivery) drainState(v *api.SwitchVLAN) vlanDrain {
	state := vlanDrainState(v)
	if !d.switchlet || state == drainFailed {
		return state
	}
	if applied, _, _ := vlanDeliveryState(v); applied {
		if _, reported := d.reported(v); reported {
			return drainDone
		}
	}
	return drainPending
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
			if _, ok := recordedVLANMembers(&list.Items[i])[obj.GetName()]; ok {
				reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&list.Items[i])})
			}
		}
		return reqs
	})
}
