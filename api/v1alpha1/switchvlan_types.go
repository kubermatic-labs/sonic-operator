// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// VLANManagementPolicy controls whether VLAN configuration may be changed.
// +kubebuilder:validation:Enum=Observe;Manage
type VLANManagementPolicy string

const (
	VLANManagementPolicyObserve VLANManagementPolicy = "Observe"
	VLANManagementPolicyManage  VLANManagementPolicy = "Manage"
)

// VLANReconcilePolicy selects which members the operator may remove: none
// (Additive), or those it added itself (Owned).
// +kubebuilder:validation:Enum=Additive;Owned
type VLANReconcilePolicy string

const (
	VLANReconcilePolicyAdditive VLANReconcilePolicy = "Additive"
	VLANReconcilePolicyOwned    VLANReconcilePolicy = "Owned"
)

// VLANDeletionPolicy selects release-only or guarded deletion for owned VLANs.
// +kubebuilder:validation:Enum=Orphan;Delete
type VLANDeletionPolicy string

const (
	VLANDeletionPolicyOrphan VLANDeletionPolicy = "Orphan"
	VLANDeletionPolicyDelete VLANDeletionPolicy = "Delete"
)

// SwitchVLANReference identifies the cluster-scoped Switch to configure.
type SwitchVLANReference struct {
	// Name is the name of an existing Switch.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
}

// SwitchVLANMember declares a Layer-2 membership.
type SwitchVLANMember struct {
	// InterfaceName is the canonical SONiC Ethernet or PortChannel name, not an alias.
	// +required
	// +kubebuilder:validation:Pattern=`^(Ethernet(0|[1-9][0-9]*)|PortChannel(0|[1-9][0-9]{0,3}))$`
	InterfaceName string `json:"interfaceName"`
	// TaggingMode is the tagging mode of the member.
	// +required
	// +kubebuilder:validation:Enum=tagged;untagged
	TaggingMode string `json:"taggingMode"`
}

// SwitchVLANConditionDowngraded is True while the switch applies the
// SwitchVLAN with a weaker policy than spec.reconcilePolicy and
// spec.deletionPolicy ask for. It is absent otherwise.
const SwitchVLANConditionDowngraded = "Downgraded"

// SwitchVLANConditionHeld says whether a SwitchVLAN waits for its switch, or
// was left out for a reason of its own. It is True while the compiler holds
// the whole SwitchConfig of the switch back, whatever the reason: that says
// nothing about this SwitchVLAN, which goes to the switch once the hold ends.
// It is False when the SwitchVLAN itself is left out of the SwitchConfig, so
// that waiting does not help until it, or an object it conflicts with,
// changes. The reason and message are those of the hold, or of Compiled. It is
// absent otherwise.
const SwitchVLANConditionHeld = "Held"

// SwitchVLANReasonSwitchletAdditive is the reason of the Downgraded condition
// on a switch whose switchlet predates VLAN ownership and applies every VLAN
// as Additive.
const SwitchVLANReasonSwitchletAdditive = "SwitchletAdditive"

// SwitchVLANReasonSwitchletNoDeletion is the reason of the Downgraded
// condition on a switch whose switchlet removes members (Owned) but keeps no
// ownership record, so that deletionPolicy Delete is not in effect.
const SwitchVLANReasonSwitchletNoDeletion = "SwitchletNoDeletion"

// SwitchVLANSpec declares a VLAN and the members that must exist.
type SwitchVLANSpec struct {
	// SwitchRef is immutable. Only one CR may claim a switch/VLAN pair.
	// +required
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="switchRef is immutable"
	SwitchRef SwitchVLANReference `json:"switchRef"`
	// VLANID is immutable and excludes reserved VLAN IDs.
	// +required
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=4094
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="vlanID is immutable"
	VLANID uint32 `json:"vlanID"`
	// ManagementPolicy defaults to Observe, which leaves the VLAN alone. Manage
	// also needs the write ceiling of the switchlet to allow it.
	// +optional
	// +kubebuilder:default=Observe
	ManagementPolicy VLANManagementPolicy `json:"managementPolicy,omitempty"`
	// ReconcilePolicy defaults to Additive, which never removes a member.
	// Owned also removes members that the operator added itself and that are
	// no longer declared; it never removes members that were there before or
	// that others added.
	// +optional
	// +kubebuilder:default=Additive
	ReconcilePolicy VLANReconcilePolicy `json:"reconcilePolicy,omitempty"`
	// DeletionPolicy defaults to Orphan, which leaves the VLAN and its members
	// on the switch. Delete under Owned removes the members and the VLAN
	// that the operator added, once the SwitchVLAN is gone, and keeps a VLAN
	// that still has other members or is still used. Under Additive it has no
	// effect.
	// +optional
	// +kubebuilder:default=Orphan
	DeletionPolicy VLANDeletionPolicy `json:"deletionPolicy,omitempty"`
	// Members are the members the VLAN must have. ReconcilePolicy says what
	// happens to a removed one.
	// +optional
	// +listType=map
	// +listMapKey=interfaceName
	Members []SwitchVLANMember `json:"members,omitempty"`
}

// SwitchVLANObservedMember includes unmanaged members, which may use interface
// names outside the Ethernet/PortChannel scope allowed in spec.
type SwitchVLANObservedMember struct {
	InterfaceName string `json:"interfaceName"`
	TaggingMode   string `json:"taggingMode"`
}

// SwitchVLANStatus reports configuration, not dataplane or forwarding health.
type SwitchVLANStatus struct {
	// ObservedGeneration is the generation last attempted by the controller.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// RuntimeVerified confirms CONFIG_DB only, not ASIC state or forwarding.
	// +optional
	RuntimeVerified bool `json:"runtimeVerified,omitempty"`
	// PersistenceVerified confirms the switchlet's durable configuration save.
	// +optional
	PersistenceVerified bool `json:"persistenceVerified,omitempty"`
	// Exists is unset when existence could not be determined in this attempt.
	// +optional
	Exists *bool `json:"exists,omitempty"`
	// Members is the latest successful observation, including unmanaged members.
	// +optional
	// +listType=map
	// +listMapKey=interfaceName
	Members []SwitchVLANObservedMember `json:"members,omitempty"`
	// Ready and Synced are true only after confirming the requested configuration.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:printcolumn:name="Switch",type=string,JSONPath=`.spec.switchRef.name`
// +kubebuilder:printcolumn:name="VLAN",type=integer,JSONPath=`.spec.vlanID`
// +kubebuilder:printcolumn:name="Policy",type=string,JSONPath=`.spec.managementPolicy`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Synced",type=string,JSONPath=`.status.conditions[?(@.type=="Synced")].status`
// +kubebuilder:printcolumn:name="Reason",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].reason`,priority=1
// +kubebuilder:printcolumn:name="Reconcile",type=string,JSONPath=`.spec.reconcilePolicy`,priority=1
// +kubebuilder:printcolumn:name="Deletion",type=string,JSONPath=`.spec.deletionPolicy`,priority=1
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// SwitchVLAN manages Layer-2 VLAN configuration. Additive is the safe default.
type SwitchVLAN struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	// +required
	Spec SwitchVLANSpec `json:"spec"`
	// +optional
	Status SwitchVLANStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// SwitchVLANList contains a list of SwitchVLAN resources.
type SwitchVLANList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []SwitchVLAN `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(GroupVersion, &SwitchVLAN{}, &SwitchVLANList{})
		return nil
	})
}
