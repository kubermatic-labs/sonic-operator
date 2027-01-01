// SPDX-License-Identifier: Apache-2.0
package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

type SwitchArtifactSpec struct {
	// Switchlet declares the switchlet release of the switch. The switch
	// reads this object itself, so it must be named after the switch and live
	// in the sonic-switches namespace.
	// +required
	Switchlet *ArtifactSwitchletRelease `json:"switchlet"`
	// Watchdog declares the release of the rollback watchdog, the program that
	// rolls a SwitchConfig back when the switchlet cannot. The switch replaces it
	// before the switchlet, and leaves the switchlet alone if that fails. Without
	// this field the installed watchdog stays. The manager must run with
	// --allow-watchdog-upgrades.
	// +optional
	Watchdog *ArtifactSwitchletRelease `json:"watchdog,omitempty"`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="switchName is immutable"
	SwitchName string `json:"switchName"`
	// +kubebuilder:default=Observe
	// +kubebuilder:validation:Enum=Observe;Manage
	ManagementPolicy string `json:"managementPolicy,omitempty"`
}

// ArtifactSwitchletRelease names the binary of the switchlet or of the rollback
// watchdog.
type ArtifactSwitchletRelease struct {
	// URL is where the switch downloads the binary (http or https). Every
	// reader of this object sees it: it must not hold a user name or a
	// password.
	// +kubebuilder:validation:MaxLength=2048
	// +kubebuilder:validation:Pattern=`^https?://[^/?#@\s]+(/[^\s]*)?$`
	URL string `json:"url"`
	// SHA256 of the binary. The switch checks it before the binary is
	// staged and again before it is installed.
	// +kubebuilder:validation:Pattern=`^[a-f0-9]{64}$`
	SHA256 string `json:"sha256"`
}

// Phases of ArtifactSwitchletStatus that the switchlet itself reports. The
// others are the phases of the switch's artifact supervisor.
const (
	// ArtifactSwitchletPreparing: the switch took the release up and
	// downloads or requests it. Nothing is installed.
	ArtifactSwitchletPreparing = "Preparing"
	// ArtifactSwitchletWithdrawn: the release was withdrawn before the
	// switch installed anything of it.
	ArtifactSwitchletWithdrawn = "Withdrawn"

	ArtifactPhaseConfirmed  = "Confirmed"
	ArtifactPhaseRolledBack = "RolledBack"
	ArtifactPhaseConflict   = "Conflict"
)

// ArtifactSwitchletStatus is the switch's report about a switchlet release.
type ArtifactSwitchletStatus struct {
	// Generation of the SwitchArtifact this report is about.
	Generation int64 `json:"generation"`
	// SHA256 of the declared binary.
	// +kubebuilder:validation:MaxLength=64
	SHA256 string `json:"sha256"`
	// Phase is Preparing, Withdrawn or a phase of the switch's supervisor:
	// Staged, Installing, Activating, AwaitingConfirmation, Confirmed,
	// RollingBack, RolledBack, Conflict and the boot recovery phases.
	// +kubebuilder:validation:MaxLength=64
	Phase string `json:"phase"`
	// Reason is why the release is not running, for example DownloadFailed,
	// HealthUnverified or SwitchletUnproven.
	// +kubebuilder:validation:MaxLength=64
	// +optional
	Reason string `json:"reason,omitempty"`
	// +kubebuilder:validation:MaxLength=1024
	// +optional
	Message string `json:"message,omitempty"`
	// Attempt counts the installations of this generation.
	// +optional
	Attempt int32 `json:"attempt,omitempty"`
	// Final says that the switch does nothing more for this generation.
	// +optional
	Final bool `json:"final,omitempty"`
	// RunningSHA256 is the binary the reporting switchlet runs.
	// +kubebuilder:validation:MaxLength=64
	// +optional
	RunningSHA256 string `json:"runningSHA256,omitempty"`
}

// ArtifactWatchdogStatus is the switch's report about a release of the rollback
// watchdog.
type ArtifactWatchdogStatus struct {
	// Generation of the SwitchArtifact this report is about.
	Generation int64 `json:"generation"`
	// SHA256 of the declared binary.
	// +kubebuilder:validation:MaxLength=64
	SHA256 string `json:"sha256"`
	// Phase is Preparing, Withdrawn or a phase of the switch's supervisor:
	// Staged, Rehearsing, Rehearsed, Installing, Proving, Confirmed,
	// RollingBack, RolledBack or Conflict.
	// +kubebuilder:validation:MaxLength=64
	Phase string `json:"phase"`
	// Reason is why the release is not installed, for example DownloadFailed,
	// RehearsalFailed, ProofFailed or OtherImage.
	// +kubebuilder:validation:MaxLength=64
	// +optional
	Reason string `json:"reason,omitempty"`
	// +kubebuilder:validation:MaxLength=1024
	// +optional
	Message string `json:"message,omitempty"`
	// Final says that the switch does nothing more for this generation.
	// +optional
	Final bool `json:"final,omitempty"`
	// InstalledSHA256 is the installed watchdog.
	// +kubebuilder:validation:MaxLength=64
	// +optional
	InstalledSHA256 string `json:"installedSHA256,omitempty"`
}

// Settled reports that nothing of the reported generation is in flight on
// the switch. A settled report that is not Final may be tried again.
func (s *ArtifactSwitchletStatus) Settled() bool {
	if s == nil {
		return true
	}
	switch s.Phase {
	case ArtifactPhaseConfirmed, ArtifactPhaseRolledBack, ArtifactPhaseConflict, ArtifactSwitchletWithdrawn:
		return true
	}
	return false
}

type SwitchArtifactStatus struct {
	// ReleasedGeneration is the generation of a switchlet release that the
	// manager let go: its checks passed. The switch installs no other
	// generation. Written by the manager only.
	// +optional
	ReleasedGeneration int64 `json:"releasedGeneration,omitempty"`
	// Switchlet is what the switch reports about a switchlet release. A switch
	// may write this field and watchdog, and no other. While the watchdog of the
	// same generation is replaced, the phase is Preparing.
	// +optional
	Switchlet *ArtifactSwitchletStatus `json:"switchlet,omitempty"`
	// Watchdog is what the switch reports about a release of the rollback
	// watchdog.
	// +optional
	Watchdog              *ArtifactWatchdogStatus `json:"watchdog,omitempty"`
	RecoveryReason        string                  `json:"recoveryReason,omitempty"`
	ObservedGeneration    int64                   `json:"observedGeneration,omitempty"`
	ConfigurationVerified bool                    `json:"configurationVerified,omitempty"`
	RuntimeVerified       bool                    `json:"runtimeVerified,omitempty"`
	PersistenceVerified   bool                    `json:"persistenceVerified,omitempty"`
	RecoveryPhase         string                  `json:"recoveryPhase,omitempty"`
	// Identity is the SHA256 of the declared switchlet.
	Identity string `json:"identity,omitempty"`
	// ConfirmedGeneration is the generation whose declaration the switch last
	// confirmed.
	ConfirmedGeneration int64 `json:"confirmedGeneration,omitempty"`
	// RolledBackGeneration is the generation whose declaration the switch
	// last rolled back. It is not installed again.
	// +optional
	RolledBackGeneration int64 `json:"rolledBackGeneration,omitempty"`
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced
// +kubebuilder:printcolumn:name="Switch",type=string,JSONPath=`.spec.switchName`
// +kubebuilder:printcolumn:name="Policy",type=string,JSONPath=`.spec.managementPolicy`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.recoveryPhase`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Reason",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].reason`,priority=1
// +kubebuilder:printcolumn:name="Generation",type=integer,JSONPath=`.metadata.generation`,priority=1
// +kubebuilder:printcolumn:name="Confirmed",type=integer,JSONPath=`.status.confirmedGeneration`,priority=1
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:validation:XValidation:rule="self.metadata.name == self.spec.switchName",message="a SwitchArtifact must be named after its switch: the switch may read only the object of its own name"
type SwitchArtifact struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              SwitchArtifactSpec `json:"spec"`
	// +optional
	Status SwitchArtifactStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type SwitchArtifactList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []SwitchArtifact `json:"items"`
}

// SwitchArtifactFinalizer keeps a SwitchArtifact with a released switchlet
// while the switch may still be changing for it, so that deleting it does
// not lift the spine and MLAG gate. The manager removes it once the switch
// settled, the Switch is gone, or no change can be running any more.
const SwitchArtifactFinalizer = "sonic.k8c.io/switchlet-upgrade"

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(GroupVersion, &SwitchArtifact{}, &SwitchArtifactList{})
		return nil
	})
}
