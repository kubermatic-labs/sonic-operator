// SPDX-License-Identifier: Apache-2.0

package removedflags

import (
	"strings"
	"testing"
)

func TestCheck(t *testing.T) {
	removed := map[string]string{"old": "use --new", "gone": "nothing replaces it"}
	for _, ok := range [][]string{nil, {"--new", "--older=1", "old", "-v=1"}, {"--", "--old"}} {
		if err := Check(ok, removed); err != nil {
			t.Errorf("Check(%q) = %v", ok, err)
		}
	}
	for _, args := range [][]string{{"--old"}, {"-old=false"}, {"--x", "y", "--old", "true"}} {
		if err := Check(args, removed); err == nil || !strings.Contains(err.Error(), "--old: use --new") {
			t.Errorf("Check(%q) = %v", args, err)
		}
	}
	if err := Check([]string{"--old", "--gone=1"}, removed); err == nil || !strings.Contains(err.Error(), "--old: use --new") || !strings.Contains(err.Error(), "--gone: nothing") {
		t.Errorf("not every removed flag is named: %v", err)
	}
}
