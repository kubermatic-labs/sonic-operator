// SPDX-License-Identifier: Apache-2.0
package transport

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRemoveStaleTLSMaterialKeepsCurrentAndUnrelated(t *testing.T) {
	dir := t.TempDir()
	current := "0123456789abcdef0123456789abcdef"
	stale := "fedcba9876543210fedcba9876543210"
	for _, name := range []string{current, stale, "not-material"} {
		if err := os.Mkdir(filepath.Join(dir, name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "loaded-tls.json"), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}

	removeStaleTLSMaterial(dir, current)

	for name, want := range map[string]bool{current: true, stale: false, "not-material": true, "loaded-tls.json": true} {
		_, err := os.Stat(filepath.Join(dir, name))
		if exists := err == nil; exists != want {
			t.Errorf("%s exists=%v, want %v", name, exists, want)
		}
	}
}
