// SPDX-License-Identifier: Apache-2.0

package ztp

import (
	"encoding/json"
	"fmt"
	"regexp"

	networkingv1alpha1 "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

// The patterns of BaseBreakout, checked again in case the installed CRD is
// older than the manager.
var (
	breakoutPort = regexp.MustCompile(`^Ethernet(0|[1-9][0-9]*)$`)
	breakoutMode = regexp.MustCompile(`^[1-9][0-9]{0,5}x[1-9][0-9]{0,5}G?(\[[1-9][0-9]{0,5}G?(,[1-9][0-9]{0,5}G?)*\])?(\([1-9][0-9]{0,5}\))?(\+[1-9][0-9]{0,5}x[1-9][0-9]{0,5}G?(\[[1-9][0-9]{0,5}G?(,[1-9][0-9]{0,5}G?)*\])?(\([1-9][0-9]{0,5}\))?)*$`)
)

// baseBreakouts returns the breakouts as the JSON list the script reads, or
// "" without any. Whether the platform has the port and the mode is known
// only on the switch.
func baseBreakouts(breakouts []networkingv1alpha1.BaseBreakout) (string, error) {
	if len(breakouts) == 0 {
		return "", nil
	}
	seen := map[string]bool{}
	for _, b := range breakouts {
		if !breakoutPort.MatchString(b.Port) {
			return "", fmt.Errorf("spec.baseConfiguration.breakouts: %q is not a parent port name such as Ethernet0", b.Port)
		}
		if !breakoutMode.MatchString(b.Mode) {
			return "", fmt.Errorf("spec.baseConfiguration.breakouts: %q is not a breakout mode such as 4x25G (port %s)", b.Mode, b.Port)
		}
		if seen[b.Port] {
			return "", fmt.Errorf("spec.baseConfiguration.breakouts names %s twice", b.Port)
		}
		seen[b.Port] = true
	}
	data, err := json.Marshal(breakouts)
	return string(data), err
}
