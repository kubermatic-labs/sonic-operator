// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"fmt"
	"regexp"
	"strings"
)

// breakoutPlatform is what the platform files offer for one parent port.
type breakoutPlatform struct {
	Port        string `json:"port"`
	Lanes       string `json:"lanes"`
	DefaultMode string `json:"default_mode"`
	// Modes are the PORT rows SONiC creates for each mode, by port name.
	Modes map[string]vlanChangeDB `json:"modes"`
}

var breakoutMetadataName = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.-]*$`)

func breakoutLanes(value string) (map[string]bool, error) {
	lanes := map[string]bool{}
	for _, lane := range strings.Split(value, ",") {
		if !breakoutDecimal.MatchString(lane) || lanes[lane] {
			return nil, fmt.Errorf("invalid or duplicate lane")
		}
		lanes[lane] = true
	}
	return lanes, nil
}

var breakoutDecimal = regexp.MustCompile(`^(0|[1-9][0-9]*)$`)

func validateBreakoutPlatform(p *breakoutPlatform) error {
	if p == nil {
		return fmt.Errorf("missing platform capability")
	}
	if _, valid := ethernetNumber(p.Port); !valid {
		return fmt.Errorf("invalid platform parent")
	}
	lanes, err := breakoutLanes(p.Lanes)
	if err != nil {
		return err
	}
	if len(p.Modes) == 0 || p.Modes[p.DefaultMode] == nil {
		return fmt.Errorf("missing HwSKU default mode")
	}
	for mode, children := range p.Modes {
		if len(mode) > 64 || !vlanAuthorityBreakoutMode.MatchString(mode) || len(children) == 0 {
			return fmt.Errorf("invalid platform mode")
		}
		seen := map[string]bool{}
		for name, fields := range children {
			if _, valid := ethernetNumber(name); !valid {
				return fmt.Errorf("invalid generated child name")
			}
			if !breakoutDecimal.MatchString(fields["speed"]) || fields["speed"] == "0" {
				return fmt.Errorf("invalid generated speed")
			}
			childLanes, err := breakoutLanes(fields["lanes"])
			if err != nil {
				return err
			}
			for lane := range childLanes {
				if !lanes[lane] || seen[lane] {
					return fmt.Errorf("overlapping or foreign generated lanes")
				}
				seen[lane] = true
			}
		}
		if len(seen) != len(lanes) {
			return fmt.Errorf("mode does not cover exact parent lanes")
		}
	}
	return nil
}
