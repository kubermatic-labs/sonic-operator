// SPDX-License-Identifier: Apache-2.0
package artifact

import (
	"bytes"
	"slices"
	"testing"
)

func TestRecoverySetOfASwitchlet(t *testing.T) {
	unit, err := SwitchletUnit(*switchletOptions("ABC123"))
	if err != nil {
		t.Fatal(err)
	}
	old, candidate := []byte("old"), []byte("candidate")
	accepted := []string{Digest(old), Digest(candidate)}
	set := func() []stagedPlan {
		return []stagedPlan{
			{file: File{Slot: slotBinary, Data: candidate}, record: savedFile{Existed: true, PreviousMode: 0755}, previous: old},
			{file: File{Slot: slotUnit, Data: unit}, record: savedFile{Existed: true, PreviousMode: 0644}, previous: unit},
		}
	}
	if err := validateSwitchletPlans(accepted, set()); err != nil {
		t.Fatal(err)
	}
	other, _ := SwitchletUnit(*switchletOptions("OTHER"))
	for name, change := range map[string]func([]stagedPlan) []stagedPlan{
		"empty":             func([]stagedPlan) []stagedPlan { return nil },
		"no binary":         func(p []stagedPlan) []stagedPlan { return p[1:] },
		"no unit":           func(p []stagedPlan) []stagedPlan { return p[:1] },
		"another file":      func(p []stagedPlan) []stagedPlan { return append(p, stagedPlan{file: File{Slot: "SwitchletKey"}}) },
		"no previous":       func(p []stagedPlan) []stagedPlan { p[0].record.Existed = false; return p },
		"previous mode":     func(p []stagedPlan) []stagedPlan { p[0].record.PreviousMode = 0600; return p },
		"unlisted previous": func(p []stagedPlan) []stagedPlan { p[0].previous = []byte("x"); return p },
		"unlisted next":     func(p []stagedPlan) []stagedPlan { p[0].file.Data = []byte("x"); return p },
		"other serial":      func(p []stagedPlan) []stagedPlan { p[1].previous = other; return p },
		"edited unit": func(p []stagedPlan) []stagedPlan {
			p[1].previous = append(bytes.Clone(unit), []byte("ExecStartPost=/bin/false\n")...)
			return p
		},
	} {
		if validateSwitchletPlans(slices.Clone(accepted), change(set())) == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if validateSwitchletPlans(nil, set()) == nil {
		t.Error("accepted without a policy")
	}
}
