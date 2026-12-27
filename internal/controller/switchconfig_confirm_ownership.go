// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"strconv"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

// switchConfigConfirmOwnershipAnnotation on a SwitchConfig confirms the
// claims of the named generation after the switch reported
// OwnershipUnknown. Its value is the generation number.
const switchConfigConfirmOwnershipAnnotation = "sonic.k8c.io/confirm-ownership"

// confirmedOwnership returns the generation an operator confirmed with the
// confirm-ownership annotation, or 0.
func confirmedOwnership(sc *api.SwitchConfig) int64 {
	if value, ok := sc.Annotations[switchConfigConfirmOwnershipAnnotation]; ok {
		if generation, err := strconv.ParseInt(value, 10, 64); err == nil && generation > 0 {
			return generation
		}
	}
	return 0
}
