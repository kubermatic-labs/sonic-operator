// SPDX-License-Identifier: Apache-2.0
package artifact

import (
	"context"
	"fmt"
	"path/filepath"
	"time"

	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/artifactstate"
)

func (e *Engine) reservationDir() string { return filepath.Join(e.root.Name(), e.state) }
func (e *Engine) reservation(j *journal, phase string) error {
	return artifactstate.Store(e.reservationDir(), artifactstate.Reservation{Version: 1, Owner: j.Owner, Token: j.Token, Manifest: j.Identity, Phase: phase})
}
func (e *Engine) reserve(j *journal) error {
	if err := e.reservation(j, "Active"); err != nil {
		return err
	}
	j.Reserved = true
	return nil
}
func (e *Engine) release(j *journal) error {
	if !j.Reserved {
		return nil
	}
	if err := e.reservation(j, "Idle"); err != nil {
		return err
	}
	j.Reserved = false
	return e.save(j)
}

// Dependency restoration never changes CONFIG_DB or a foreign
// journal. Its authority is the already-published reservation and validated old
// Switchlet* slot content. The restored switchlet may then finish existing foreign recovery.
//
//nolint:gocyclo // Existing safety-check sequence; split only with dedicated tests.
func (e *Engine) restoreSwitchletDependencyContext(ctx context.Context, now time.Time) error {
	if err := e.mu.LockContext(ctx); err != nil {
		return err
	}
	j, err := e.load()
	e.mu.Unlock()
	if err != nil || j == nil {
		return err
	}
	if j.Reserved && (j.Phase == "Confirmed" || j.Phase == "RolledBack") && e.SwitchletRecoveryGuard != nil {
		return e.SwitchletRecoveryGuard(ctx, j.Owner, j.Token, j.Identity, func() error {
			if err := e.mu.LockContext(ctx); err != nil {
				return err
			}
			defer e.mu.Unlock()
			return e.release(j)
		})
	}
	if !j.Reserved || (!e.expired(j, now) && j.Phase != "WaitingForeign" && j.Phase != "RestoringSwitchlet") {
		return fmt.Errorf("foreign recovery blocks artifact continuation")
	}
	r, err := artifactstate.Read(e.reservationDir())
	if err != nil || r == nil || r.Owner != j.Owner || r.Token != j.Token || r.Manifest != j.Identity || r.Phase == "Idle" {
		return fmt.Errorf("switchlet restoration has no valid reservation")
	}
	if e.SwitchletRecoveryGuard == nil || e.ActivateSwitchletRecovery == nil || e.SwitchletRecoveryHealth == nil {
		return fmt.Errorf("switchlet dependency recovery unavailable")
	}
	return e.SwitchletRecoveryGuard(ctx, j.Owner, j.Token, j.Identity, func() error {
		if err := e.mu.LockContext(ctx); err != nil {
			return err
		}
		defer e.mu.Unlock()
		current, err := e.load()
		if err != nil || current == nil || current.Token != j.Token {
			return fmt.Errorf("switchlet recovery identity changed")
		}
		j = current
		if j.Phase == "WaitingForeign" {
			return nil
		}
		if j.Phase != "RestoringSwitchlet" {
			j.RollbackPID = ""
			if e.ProcessID != nil {
				j.RollbackPID = e.ProcessID()
			}
			j.Phase = "RestoringSwitchlet"
			j.Reason = "ForeignRecoveryDependency"
			if err := e.save(j); err != nil {
				return err
			}
		}
		found := false
		replay := j.Files
		source := *j
		which := "old"
		if j.BootPriorPhase != "" && j.Active != nil {
			replay = append([]savedFile(nil), j.Active.Files...)
			source.Token = j.Active.Token
			which = "new"
			for i := range replay {
				replay[i].Existed = true
				replay[i].PreviousHash = replay[i].Hash
				replay[i].PreviousMode = replay[i].Mode
			}
		}
		// Validate the complete restricted replay before touching any destination.
		if err := e.validateProtectedSwitchlet(&source, which, replay); err != nil {
			return err
		}
		for i, f := range replay {
			if !f.Existed {
				return fmt.Errorf("no previous working switchlet input")
			}
			data, _, err := e.read(e.storage(&source, which, i))
			if err != nil || Digest(data) != f.PreviousHash {
				return fmt.Errorf("switchlet recovery content invalid")
			}
			if f.Slot == slotBinary {
				if err := validateRelease(e.accepted(j), Digest(data)); err != nil {
					return err
				}
				found = true
			}
		}
		if !found {
			return fmt.Errorf("switchlet binary must be declared for dependency recovery")
		}
		if !j.DependencyActivated {
			for i, f := range replay {
				data, _, _ := e.read(e.storage(&source, which, i))
				if err := e.atomic(f.Path, data, f.PreviousMode); err != nil {
					return err
				}
			}
			if err := e.ActivateSwitchletRecovery(); err != nil {
				return err
			}
			j.DependencyActivated = true
			if err := e.save(j); err != nil {
				return err
			}
		}
		if err := e.SwitchletRecoveryHealth(); err != nil {
			return err
		}
		j.Phase = "WaitingForeign"
		if err := e.save(j); err != nil {
			return err
		}
		return e.reservation(j, "ForeignRecovery")
	})
}
