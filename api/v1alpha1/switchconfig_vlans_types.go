// SPDX-License-Identifier: Apache-2.0

package v1alpha1

// SwitchConfigCapabilityVLANOwnership is the status.driver capability of a
// switchlet that applies spec.vlans[].reconcilePolicy Owned and reports
// status.vlans. A switchlet without it applies every VLAN as Additive.
const SwitchConfigCapabilityVLANOwnership = "vlan-ownership"

// SwitchConfigCapabilityVLANDeletion is the status.driver capability of a
// switchlet that applies spec.vlans[].deletionPolicy Delete: it knows the
// policy and keeps the local ownership record that the deletion needs.
const SwitchConfigCapabilityVLANDeletion = "vlan-deletion"

// SwitchConfigCapabilityVLANClaim is the status.driver capability of a
// switchlet that runs the SwitchCommand ClaimVLANs. It also has
// SwitchConfigCapabilityVLANDeletion, and serves SwitchCommands.
const SwitchConfigCapabilityVLANClaim = "vlan-claim"

// SwitchConfigVLANReconcilePolicy selects which members the switch removes
// from a VLAN: none (Additive), or those it added itself for the same owner
// (Owned).
// +kubebuilder:validation:Enum=Additive;Owned
type SwitchConfigVLANReconcilePolicy string

const (
	SwitchConfigVLANReconcilePolicyAdditive SwitchConfigVLANReconcilePolicy = "Additive"
	SwitchConfigVLANReconcilePolicyOwned    SwitchConfigVLANReconcilePolicy = "Owned"
)

// SwitchConfigVLANsStatus is the membership of the VLANs that one generation
// manages, as it is on the switch. It is evidence for that generation only.
type SwitchConfigVLANsStatus struct {
	// Generation is the generation that was applied and confirmed when the
	// members were read.
	// +required
	Generation int64 `json:"generation"`
	// Items has one entry per managed VLAN, in ascending order of the ID. A
	// managed VLAN that is missing here was left out to bound the size of
	// this object: its members are not known.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=4094
	Items []SwitchConfigVLANStatus `json:"items,omitempty"`
}

// SwitchConfigVLANStatus is the membership of one VLAN on the switch.
type SwitchConfigVLANStatus struct {
	// +required
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=4094
	ID uint32 `json:"id"`
	// Members are all members of the VLAN, also those that the operator did
	// not add, and those that SONiC has not taken out yet.
	// +optional
	// +listType=atomic
	Members []SwitchVLANObservedMember `json:"members,omitempty"`
}
