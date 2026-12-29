// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestSwitchObjectName(t *testing.T) {
	record := func(gen int64, name string) *SwitchObjectsStatus {
		return &SwitchObjectsStatus{ProvisioningGeneration: gen, Name: name}
	}
	for _, tc := range []struct {
		what          string
		gen, enrolled int64
		record        *SwitchObjectsStatus
		want          string
		recorded      bool
	}{
		{"does not enroll", 0, 0, nil, "leaf", false},
		{"not enrolled yet", 1, 0, nil, "leaf-g1", false},
		{"enrolled by an earlier release", 3, 3, nil, "leaf", false},
		{"recorded for it", 3, 3, record(3, "leaf"), "leaf", true},
		{"bumped since", 4, 3, record(3, "leaf"), "leaf-g4", false},
		{"recorded", 4, 0, record(4, "leaf-g4"), "leaf-g4", true},
		{"recorded and enrolled", 4, 4, record(4, "leaf-g4"), "leaf-g4", true},
		// The approver reports the generation as enrolled; the record is what counts.
		{"record of another switch", 4, 0, record(4, "spine-g4"), "leaf-g4", false},
		{"record of another generation's name", 4, 0, record(4, "leaf-g3"), "leaf-g4", false},
	} {
		sw := &Switch{ObjectMeta: metav1.ObjectMeta{Name: "leaf"}}
		sw.Spec.ProvisioningGeneration, sw.Status.EnrolledProvisioningGeneration, sw.Status.SwitchObjects = tc.gen, tc.enrolled, tc.record
		if got := sw.ObjectName(); got != tc.want {
			t.Errorf("%s: %s, want %s", tc.what, got, tc.want)
		}
		if _, ok := sw.RecordedObjectName(); ok != tc.recorded {
			t.Errorf("%s: recorded %t", tc.what, ok)
		}
	}
}

func TestIsSwitchObjectName(t *testing.T) {
	for name, want := range map[string]bool{
		"a": true, "a-g1": true, "a-g12": true, "a-g9223372036854775807": true,
		"a-g0": false, "a-g01": false, "a-g+1": false, "a-g": false, "a-g-1": false, "a-g9223372036854775808": false, "a-gx": false,
		"b": false, "a-g2-g1": false, "ab-g1": false, "-g1": false,
	} {
		if got := IsSwitchObjectName("a", name); got != want {
			t.Errorf("%s: %t, want %t", name, got, want)
		}
	}
	if !IsSwitchObjectName("a-g2", "a-g2-g1") {
		t.Error("a-g2-g1 is generation 1 of a-g2")
	}
}
