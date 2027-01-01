// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// SwitchConfigMLAGMode says what a switchlet does with spec.mlag.
// +kubebuilder:validation:Enum=CheckOnly;Apply
type SwitchConfigMLAGMode string

const (
	// SwitchConfigMLAGCheckOnly asks the switchlet to check whether the switch
	// could take the section, and to report it in status.mlag. Nothing of the
	// section is written, and MLAG configuration that the switch already has
	// stays as it is. It is the meaning of a missing mode.
	SwitchConfigMLAGCheckOnly SwitchConfigMLAGMode = "CheckOnly"
	// SwitchConfigMLAGApply releases the section: the switchlet applies it with
	// the rest of the generation.
	SwitchConfigMLAGApply SwitchConfigMLAGMode = "Apply"
)

// SwitchConfigCapabilitySwitchletUpgrade in status.driver.capabilities says
// that the switch has the artifact supervisor with a policy that accepts
// declared switchlet releases (SwitchArtifact spec.switchlet).
const SwitchConfigCapabilitySwitchletUpgrade = "switchlet-upgrade"

// SwitchConfigCapabilityWatchdogUpgrade says that the artifact supervisor and the
// switchlet can also replace the rollback watchdog (SwitchArtifact
// spec.watchdog).
const SwitchConfigCapabilityWatchdogUpgrade = "watchdog-upgrade"

// SwitchConfigCapabilityMLAG in status.driver.capabilities says that the
// switchlet understands spec.mlag. The compiler writes the section only for a
// pair of switches that both report it.
const SwitchConfigCapabilityMLAG = "mlag"

// Reasons of status.mlag. Eligible is the only one with eligible true.
const (
	SwitchConfigMLAGReasonEligible = "Eligible"
	// SwitchConfigMLAGReasonWriteCeiling: the switchlet's local write ceiling does
	// not allow MLAG.
	SwitchConfigMLAGReasonWriteCeiling = "OutsideWriteCeiling"
	// SwitchConfigMLAGReasonConsumer: the trusted, running iccpd and mclagsyncd
	// were not found.
	SwitchConfigMLAGReasonConsumer = "ConsumerNotReady"
	// SwitchConfigMLAGReasonDependency: a port channel or the local address is
	// missing or unusable, or the switch has another MLAG domain.
	SwitchConfigMLAGReasonDependency = "DependencyMissing"
	// SwitchConfigMLAGReasonUnreachable: the peer address is not reachable from
	// the local address over a data-plane interface.
	SwitchConfigMLAGReasonUnreachable = "PeerUnreachable"
	// SwitchConfigMLAGReasonConflict: the section would change or remove MLAG
	// configuration that the switch has, which the switchlet never does.
	SwitchConfigMLAGReasonConflict = "ConfigurationConflict"
	// SwitchConfigMLAGReasonCheckFailed: the check itself failed.
	SwitchConfigMLAGReasonCheckFailed = "CheckFailed"
)

// SwitchConfigMLAGStatus is a switchlet's check of spec.mlag on its own
// switch. It is written only while spec.mlag.mode is CheckOnly, and stays as
// it is once the section is released.
type SwitchConfigMLAGStatus struct {
	// CheckID is the spec.mlag.checkID that was checked.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	CheckID string `json:"checkID"`
	// Eligible is true when the switch could take the section when it was
	// checked.
	// +required
	Eligible bool `json:"eligible"`
	// Reason is Eligible, or why the switch could not take the section.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	Reason string `json:"reason"`
	// Message explains the reason.
	// +optional
	// +kubebuilder:validation:MaxLength=1024
	Message string `json:"message,omitempty"`
	// CheckedAt is when the check ran, by the switch's clock.
	// +required
	CheckedAt metav1.Time `json:"checkedAt"`
}
