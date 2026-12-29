// SPDX-License-Identifier: Apache-2.0
package artifact

import (
	"fmt"
	"slices"
)

func validateRelease(accepted []string, binarySHA256 string) error {
	if !shaPattern.MatchString(binarySHA256) || !slices.Contains(accepted, binarySHA256) {
		return fmt.Errorf("switchlet binary is outside accepted release set")
	}
	return nil
}

// validateSwitchletPlans checks the recovery set of a switchlet: the binary and the
// unit, each with a previous version that can be restored.
func validateSwitchletPlans(accepted []string, plans []stagedPlan) error {
	switchlet := map[string]stagedPlan{}
	for _, p := range plans {
		switchlet[p.file.Slot] = p
	}
	binary, hasBinary := switchlet[slotBinary]
	unit, hasUnit := switchlet[slotUnit]
	if len(plans) != 2 || !hasBinary || !hasUnit {
		return fmt.Errorf("the recovery set of a switchlet is SwitchletBinary and SwitchletUnit only")
	}
	for _, p := range plans {
		if !p.record.Existed || len(p.previous) == 0 {
			return fmt.Errorf("protected old switchlet input required")
		}
		if _, mode, _ := destination(p.file.Slot); p.record.PreviousMode != mode {
			return fmt.Errorf("protected old switchlet input mode is not restorable")
		}
	}
	old, err := releaseSwitchletOptions(unit.previous)
	if err != nil {
		return err
	}
	next, err := releaseSwitchletOptions(unit.file.Data)
	if err != nil {
		return err
	}
	if next.Switchlet.SerialNumber != old.Switchlet.SerialNumber {
		return fmt.Errorf("the serial number of an installed switchlet cannot change; reprovision the switch")
	}
	if validateRelease(accepted, Digest(binary.file.Data)) != nil || validateRelease(accepted, Digest(binary.previous)) != nil {
		return fmt.Errorf("candidate or fallback is outside accepted release floor")
	}
	return nil
}

// Recheck protected bytes on restart and before any recovery write. Historical
// journals remain readable, but an incomplete/below-floor switchlet set stays fenced.
func (e *Engine) validateProtectedSwitchlet(j *journal, which string, files []savedFile) error {
	var plans []stagedPlan
	for i, f := range files {
		data, _, err := e.read(e.storage(j, which, i))
		hash := f.Hash
		mode := f.Mode
		if which == "old" {
			hash = f.PreviousHash
			mode = f.PreviousMode
		}
		if err != nil || Digest(data) != hash {
			return fmt.Errorf("protected switchlet recovery identity unavailable")
		}
		plans = append(plans, stagedPlan{file: File{Slot: f.Slot, Data: data, SHA256: hash}, record: savedFile{Existed: true, PreviousMode: mode}, previous: data})
	}
	return validateSwitchletPlans(e.accepted(j), plans)
}
