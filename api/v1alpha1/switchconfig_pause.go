// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import "slices"

// The pause of a switch (Switch spec.paused) reaches its switchlet as
// annotations of its SwitchConfig, which only the compiler writes. They are not
// part of the spec: a change of the spec is a new metadata.generation, which
// the switch would have to apply, and which would carry whatever the pause
// holds back.
const (
	// SwitchConfigAnnotationPaused is "true" while spec.paused of the Switch
	// is set. The switchlet then starts no generation and no switchlet
	// release, and refuses SwitchCommands that change the switch. Any value
	// but "false" counts as paused.
	SwitchConfigAnnotationPaused = "sonic.k8c.io/switch-paused"
	// SwitchConfigAnnotationPauseReason is spec.pauseReason of the Switch,
	// for the switchlet's messages.
	SwitchConfigAnnotationPauseReason = "sonic.k8c.io/switch-pause-reason"
)

// SwitchConfigCapabilityPause is the status.driver capability of a switchlet
// that enforces SwitchConfigAnnotationPaused. A switchlet without it applies a
// generation that was written before the pause and runs every SwitchCommand.
const SwitchConfigCapabilityPause = "pause"

// SwitchConfigReasonPaused means the switchlet does not start the generation
// because the switch is paused. It starts the current one after the resume.
const SwitchConfigReasonPaused = SwitchReasonPaused

// SwitchConfigPaused reports whether sc tells the switchlet that its switch is
// paused.
func SwitchConfigPaused(sc *SwitchConfig) bool {
	v, ok := sc.Annotations[SwitchConfigAnnotationPaused]
	return ok && v != "false"
}

// SwitchletEnforcesPause reports whether sc carries the pause and the
// switchlet that reports into it enforces it.
func SwitchletEnforcesPause(sc *SwitchConfig) bool {
	return SwitchConfigPaused(sc) && sc.Status.Driver != nil && slices.Contains(sc.Status.Driver.Capabilities, SwitchConfigCapabilityPause)
}
