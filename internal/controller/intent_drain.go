// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

const (
	// intentDrainTimeout bounds how long a deleted Subnet waits for the
	// SwitchConfig delivery to take its ports out of its SwitchVLANs. After
	// that its SwitchVLANs are released with the ports that are left, as
	// without delivery. It bounds every wait, also while the SwitchConfig of
	// the switch is held back.
	intentDrainTimeout = 10 * time.Minute
	// intentDrainRetry is the wait between the looks at a drain.
	intentDrainRetry = 15 * time.Second
)

// drainLimit is how long a deleted Subnet waits: intentDrainTimeout, unless a
// test sets another one.
func (c *IntentCompiler) drainLimit() time.Duration {
	if c.drainTimeout > 0 {
		return c.drainTimeout
	}
	return intentDrainTimeout
}

// drainSubnetVLANs is the first step of a deleted Subnet's finalization where
// the SwitchConfig delivery removes members (#138, #140): the ports go off
// the switch through the delivery before the Subnet gives them up.
//
// For each of the Subnet's SwitchVLANs (by its status) that the delivery
// writes, it empties the member list. reconcilePolicy Owned then removes
// the members the operator added, with the generation's verification and
// rollback. Once the switch confirmed that generation and the VLAN was read
// from it again (memberGone), the ports that are gone leave the Subnet's
// member record. finalizeSubnet then deletes a SwitchVLAN whose record is
// empty, and releases one whose record still holds ports, as without
// delivery: a port that was in the VLAN before the operator managed it is
// not removed by the operator, and stays held.
//
// It reports whether to wait. A SwitchVLAN is released as before, without
// waiting, when the Subnet does not carry its own finalizer (nothing would
// keep its record) or has a status without member records (legacyRecord),
// its switch is gone or has no delivery that removes members (see
// vlanDelivery), the SwitchVLAN is not one the delivery can write (not Manage
// and Owned, another SwitchVLAN claims its VLAN, the compiler left it out), or
// the drain takes longer than intentDrainTimeout.
func (r *SubnetReconciler) drainSubnetVLANs(ctx context.Context, owner intentOwner, subnet *api.Subnet) (bool, error) {
	if !controllerutil.ContainsFinalizer(subnet, intentSubnetFinalizer) || subnetFinalized(subnet) || subnet.Status.VLANID == 0 ||
		legacyRecord(subnet) || time.Since(subnet.DeletionTimestamp.Time) > r.drainLimit() {
		return false, nil
	}
	vlans := &api.SwitchVLANList{}
	if err := r.reader().List(ctx, vlans); err != nil {
		return false, err
	}
	var waiting []string
	held, recorded := false, false
	for i := range vlans.Items {
		v := &vlans.Items[i]
		sw := v.Spec.SwitchRef.Name
		if !provenBy(owner.status, v) || !v.DeletionTimestamp.IsZero() || v.Spec.VLANID != subnet.Status.VLANID ||
			(len(v.Spec.Members) == 0 && len(owner.recorded[sw]) == 0) {
			continue
		}
		delivery, err := r.vlanDelivery(ctx, sw)
		if err != nil {
			return false, err
		}
		if !delivery.removes {
			continue
		}
		drainable, err := r.drainable(ctx, v, vlans.Items)
		if err != nil {
			return false, err
		}
		if !drainable {
			continue
		}
		if len(v.Spec.Members) > 0 {
			// Every member of the SwitchVLAN is held by the record before it
			// is taken out (write-ahead): one that the operator did not add
			// stays on the switch, and stays held.
			if all := unionMembers(owner.recorded[sw], v.Spec.Members); len(all) != len(owner.recorded[sw]) {
				owner.recorded[sw] = all
				subnet.Status.VLANMembers = vlanMembersList(owner.recorded)
				if err := r.Status().Update(ctx, subnet); err != nil {
					return false, client.IgnoreNotFound(err)
				}
			}
			emptied := v.DeepCopy()
			emptied.Spec.Members = nil
			// Update, not patch: it fails if the object changed since it
			// was read.
			if err := r.Update(ctx, emptied); err != nil {
				return false, client.IgnoreNotFound(err)
			}
			waiting = append(waiting, fmt.Sprintf("the removal of %s from SwitchVLAN %s on switch %s", memberNames(v.Spec.Members), v.Name, sw))
			continue
		}
		switch delivery.drainState(v) {
		case drainFailed:
			continue
		case drainPending:
			wait := fmt.Sprintf("the switch %s to confirm the removal of %s from SwitchVLAN %s", sw, memberNames(owner.recorded[sw]), v.Name)
			if why := heldBack(v); why != "" {
				held = true
				wait += fmt.Sprintf(" (the SwitchConfig of the switch is held back: %s)", why)
			}
			waiting = append(waiting, wait)
			continue
		}
		kept := slices.DeleteFunc(slices.Clone(owner.recorded[sw]), func(m api.SwitchVLANMember) bool { return delivery.memberGone(v, m.InterfaceName) })
		if len(kept) != len(owner.recorded[sw]) {
			owner.recorded[sw] = kept
			recorded = true
		}
	}
	if recorded {
		subnet.Status.VLANMembers = vlanMembersList(owner.recorded)
		if err := r.Status().Update(ctx, subnet); err != nil {
			return false, client.IgnoreNotFound(err)
		}
	}
	if len(waiting) == 0 {
		return false, nil
	}
	message := drainMessage(waiting, held, subnet.DeletionTimestamp.Add(r.drainLimit()))
	status := subnet.Status.DeepCopy()
	meta.SetStatusCondition(&status.Conditions, metav1.Condition{
		Type: api.IntentConditionCompiled, Status: metav1.ConditionFalse, ObservedGeneration: subnet.Generation, Reason: intentReasonPending, Message: truncateMessage(message),
	})
	if !equality.Semantic.DeepEqual(status, &subnet.Status) {
		subnet.Status = *status
		if err := r.Status().Update(ctx, subnet); err != nil {
			return false, client.IgnoreNotFound(err)
		}
	}
	return true, nil
}

// drainMessage says what a deleted Subnet waits for, and until when. held: the
// SwitchConfig of at least one of the switches is held back.
func drainMessage(waiting []string, held bool, until time.Time) string {
	sort.Strings(waiting)
	// What to do comes first: a long cause is cut at the end of the message.
	message := fmt.Sprintf("The Subnet is being deleted: its ports leave the switch through the SwitchConfig delivery first. "+
		"After %s it releases its SwitchVLANs with the ports that are left, as without delivery", until.UTC().Format(time.RFC3339))
	if held {
		message += ". No change reaches a switch whose SwitchConfig is held back. Fix the cause before that time; " +
			"otherwise the ports stay on the switch, and the VLAN ID and the ports stay blocked until the VLAN is removed from the switch and the released SwitchVLAN is deleted by hand"
	}
	return message + ". Waiting for " + strings.Join(waiting, "; ")
}

// drainable reports whether the SwitchConfig delivery can take the members
// out of the Subnet's SwitchVLAN v.
func (r *SubnetReconciler) drainable(ctx context.Context, v *api.SwitchVLAN, vlans []api.SwitchVLAN) (bool, error) {
	if v.Spec.ManagementPolicy != api.VLANManagementPolicyManage || v.Spec.ReconcilePolicy != api.VLANReconcilePolicyOwned {
		return false, nil
	}
	for i := range vlans {
		if o := &vlans[i]; o.UID != v.UID && o.Spec.SwitchRef.Name == v.Spec.SwitchRef.Name && o.Spec.VLANID == v.Spec.VLANID {
			// The SwitchConfig compiler drops both claims.
			return false, nil
		}
	}
	sw := &api.Switch{}
	if err := r.reader().Get(ctx, client.ObjectKey{Name: v.Spec.SwitchRef.Name}, sw); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	return sw.DeletionTimestamp.IsZero(), nil
}

type vlanDrain int

const (
	drainPending vlanDrain = iota
	drainDone
	drainFailed
)
