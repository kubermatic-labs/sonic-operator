// SPDX-License-Identifier: Apache-2.0

// Package enrollment implements the cluster side of switch enrollment: the
// provisioning window, single-use join tokens and the enrollment endpoint of
// the provisioning server, which turns a redeemed token into a Kubernetes
// CertificateSigningRequest. It can create CertificateSigningRequests but
// never approve them.
package enrollment

import (
	"fmt"
	"time"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

const (
	// DefaultNamespace holds the hashed join tokens, one Secret per switch
	// named after the switch. It is kept apart from sonic-switches, where
	// each switch will be able to read the Secret named after it.
	DefaultNamespace = "sonic-enrollment"

	// DefaultWindow is how long a provisioning window stays open.
	DefaultWindow = 30 * time.Minute

	// CertificateLifetime is the requested lifetime of enrollment certificates.
	CertificateLifetime = 30 * 24 * time.Hour
)

// ReopenWindow returns spec.enrollment.reopenWindow of a switch.
func ReopenWindow(sw *api.Switch) string {
	if sw.Spec.Enrollment == nil {
		return ""
	}
	return sw.Spec.Enrollment.ReopenWindow
}

// Approval returns the effective spec.enrollment.approval of a switch.
func Approval(sw *api.Switch) api.EnrollmentApproval {
	if sw.Spec.Enrollment == nil || sw.Spec.Enrollment.Approval == "" {
		return api.EnrollmentApprovalAutomatic
	}
	return sw.Spec.Enrollment.Approval
}

// WindowCurrent reports whether status.enrollment describes a window opened
// for the switch's current provisioningGeneration and reopenWindow value.
func WindowCurrent(sw *api.Switch) bool {
	st := sw.Status.Enrollment
	return sw.Spec.ProvisioningGeneration > 0 && st != nil &&
		st.ProvisioningGeneration == sw.Spec.ProvisioningGeneration &&
		st.ReopenWindow == ReopenWindow(sw) &&
		st.WindowOpenedAt != nil && st.WindowExpiresAt != nil
}

// WindowOpen reports whether the switch's current provisioning window is open at now.
func WindowOpen(sw *api.Switch, now time.Time) bool {
	return WindowCurrent(sw) && now.Before(sw.Status.Enrollment.WindowExpiresAt.Time)
}

// WindowKey identifies the current window of a switch. A join token is valid
// only in the window it was issued for.
func WindowKey(sw *api.Switch) string {
	st := sw.Status.Enrollment
	if st == nil || st.WindowOpenedAt == nil {
		return ""
	}
	return fmt.Sprintf("%d/%d/%s", st.ProvisioningGeneration, st.WindowOpenedAt.Unix(), st.ReopenWindow)
}
