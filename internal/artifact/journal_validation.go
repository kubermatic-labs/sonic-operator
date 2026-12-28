// SPDX-License-Identifier: Apache-2.0
package artifact

func validPhase(phase string) bool {
	switch phase {
	case "Staged", "Installing", "Activating", "AwaitingConfirmation", "RollingBack", "RestoringSwitchlet", "WaitingForeign", "Confirmed", "RolledBack", "Conflict", "RestoringBoot", "ActivatingBoot", "RecoveringBoot":
		return true
	}
	return false
}
func validReason(reason string) bool {
	switch reason {
	case "", "ForeignRecoveryDependency", "SourceConflict", "CandidateInstall", "CandidateActivation", "HealthUnverified", "StorageReserve", "BootRecovery", reasonUnproven:
		return true
	}
	return false
}
