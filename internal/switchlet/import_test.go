// SPDX-License-Identifier: Apache-2.0

package switchlet

import (
	"slices"
	"testing"

	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/sonic"
)

// Every kind the switchlet applies is imported, or is listed with a reason
// as not covered. A new kind fails here until one of the two is done.
func TestImportCoversEveryAppliedKind(t *testing.T) {
	imported := sonic.ImportedKinds()
	for _, kind := range supportedKinds {
		reason, excluded := sonic.ImportNotCovered[kind]
		switch covered := slices.Contains(imported, kind); {
		case covered && excluded:
			t.Errorf("%s is imported and listed as not covered", kind)
		case !covered && !excluded:
			t.Errorf("the switchlet applies %s, and the import does not know it: add an import step in internal/switchlet/sonic/network_import.go, or a reason to ImportNotCovered", kind)
		case excluded && reason == "":
			t.Errorf("%s is not covered without a reason", kind)
		}
	}
	for _, kind := range imported {
		if !SupportedKind(kind) {
			t.Errorf("the import reports %s, which the switchlet does not apply", kind)
		}
	}
	for kind := range sonic.ImportNotCovered {
		if !SupportedKind(kind) {
			t.Errorf("%s is listed as not covered, and the switchlet does not apply it", kind)
		}
	}
}
