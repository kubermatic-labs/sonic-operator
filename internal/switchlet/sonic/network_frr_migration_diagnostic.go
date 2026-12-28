// SPDX-License-Identifier: Apache-2.0

package sonic

// Reasons are code-owned constants only. Never construct this type from command
// output, config values, filesystem errors or an arbitrary error's text.
type frrMigrationDiagnostic string

func (d frrMigrationDiagnostic) Error() string { return string(d) }

func frrMigrationCommandReason(command frrMigrationCommand) frrMigrationDiagnostic {
	switch command {
	case frrMigrationRestart:
		return "RestartFailedOrTimedOut"
	case frrMigrationStartLimitProbe:
		return "ServiceReadFailed"
	default:
		return "UnsupportedProbe"
	}
}
