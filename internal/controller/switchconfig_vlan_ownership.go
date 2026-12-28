// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"fmt"
	"slices"
	"strconv"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

// vlanDeletesThroughOwnership reports whether the switch removes what the
// operator added to the VLAN once the SwitchVLAN is gone (#138).
func vlanDeletesThroughOwnership(v *api.SwitchVLAN) bool {
	return v.Spec.ReconcilePolicy == api.VLANReconcilePolicyOwned && v.Spec.DeletionPolicy == api.VLANDeletionPolicyDelete
}

// manageVLAN adds the VLAN of a managed SwitchVLAN with its policies and its
// owner. The defaults are left out: a missing policy means Additive and
// Orphan.
func (c *compiler) manageVLAN(v *api.SwitchVLAN) {
	out := c.vlan(v.Spec.VLANID)
	out.OwnerID = string(v.UID)
	if v.Spec.ReconcilePolicy == api.VLANReconcilePolicyOwned {
		out.ReconcilePolicy = api.SwitchConfigVLANReconcilePolicyOwned
	}
	if vlanDeletesThroughOwnership(v) {
		out.DeletionPolicy = api.VLANDeletionPolicyDelete
	}
}

// holdVLAN lists the VLAN of a SwitchVLAN that exists but is not applied (it
// is in Observe, or left out of the generation) with its owner. The switch
// sees only the SwitchConfig: without the owner, it would take the
// SwitchVLAN for deleted, and give up what it owns or, with deletionPolicy
// Delete, remove the VLAN. assemble marks the VLAN observed, so nothing of it
// is written. Of several SwitchVLANs that contest the VLAN ID, the oldest is
// held.
func (c *compiler) holdVLAN(v *api.SwitchVLAN) {
	if v.UID == "" || v.Spec.VLANID < 1 || v.Spec.VLANID > 4094 {
		return
	}
	if out := c.vlan(v.Spec.VLANID); out.OwnerID == "" {
		out.OwnerID = string(v.UID)
	}
}

// switchletCapable reports whether the switchlet that wrote the status of sc
// has a capability. sc may be nil.
func switchletCapable(sc *api.SwitchConfig, capability string) bool {
	return sc != nil && sc.Status.Driver != nil && slices.Contains(sc.Status.Driver.Capabilities, capability)
}

// setVLANDowngraded sets the Downgraded condition of a SwitchVLAN of sw, or
// removes it when the switch honours the requested policy (#222). A
// switchlet that does not report the capability applies every VLAN as
// Additive with deletionPolicy Orphan, whatever the SwitchConfig says.
// Additive asks for nothing more, also with deletionPolicy Delete, and an
// Authoritative VLAN is not delivered at all (Compiled is False), so only
// Owned is downgraded. sc is the switch's SwitchConfig, or nil.
func setVLANDowngraded(v *api.SwitchVLAN, sw *api.Switch, sc *api.SwitchConfig) {
	members := !switchletCapable(sc, api.SwitchConfigCapabilityVLANOwnership)
	deletion := vlanDeletesThroughOwnership(v) && (members || !switchletCapable(sc, api.SwitchConfigCapabilityVLANDeletion))
	if !sw.UsesSwitchlet() || v.Spec.ManagementPolicy != api.VLANManagementPolicyManage || v.Spec.ReconcilePolicy != api.VLANReconcilePolicyOwned ||
		(!members && !deletion) {
		meta.RemoveStatusCondition(&v.Status.Conditions, api.SwitchVLANConditionDowngraded)
		return
	}
	reason, message := api.SwitchVLANReasonSwitchletNoDeletion, fmt.Sprintf("The switchlet of switch %s does not report that it deletes VLANs (it runs without --switchconfig-ownership-file)", sw.Name)
	remedy := "Remove them on the switch by hand, or set the flag on the switch"
	if members {
		reason, message = api.SwitchVLANReasonSwitchletAdditive, fmt.Sprintf("The switchlet of switch %s does not report that it removes VLAN members, "+
			"and applies every VLAN as Additive: reconcilePolicy Owned is not in effect, and a member removed from the spec stays on the switch", sw.Name)
		remedy = "Remove them on the switch by hand, or upgrade the switch's agent"
	}
	if deletion {
		message += "; deletionPolicy Delete is not in effect, and deleting this SwitchVLAN leaves VLAN " + strconv.FormatUint(uint64(v.Spec.VLANID), 10) + " and its members on the switch"
	}
	meta.SetStatusCondition(&v.Status.Conditions, metav1.Condition{
		Type: api.SwitchVLANConditionDowngraded, Status: metav1.ConditionTrue, Reason: reason,
		Message: message + ". " + remedy, ObservedGeneration: v.Generation,
	})
}
