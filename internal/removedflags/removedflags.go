// SPDX-License-Identifier: Apache-2.0

// Package removedflags names the replacement of a flag that a release
// removed, where package flag says only "flag provided but not defined".
package removedflags

import (
	"fmt"
	"strings"
)

// Check returns an error that names every flag of args that is in removed,
// with what replaces it, or nil. It is called before flag.Parse.
func Check(args []string, removed map[string]string) error {
	var lines []string
	for _, arg := range args {
		if arg == "--" {
			break
		}
		if !strings.HasPrefix(arg, "-") {
			continue
		}
		name, _, _ := strings.Cut(strings.TrimPrefix(arg[1:], "-"), "=")
		if why, ok := removed[name]; ok {
			lines = append(lines, "--"+name+": "+why)
		}
	}
	if len(lines) == 0 {
		return nil
	}
	return fmt.Errorf("these flags were removed together with push delivery; see docs/installation/remove-push.md:\n  %s", strings.Join(lines, "\n  "))
}
