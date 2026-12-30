// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"fmt"
	"slices"
	"strings"

	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
)

// ChangedPortBreakouts returns the parent ports of requests whose breakout
// mode is another one than CONFIG_DB has. It only reads, and says nothing of
// whether the change is possible: the snapshot of the breakout table group
// checks that.
func (m *SonicBackend) ChangedPortBreakouts(ctx context.Context, requests []swtypes.PortBreakoutRequest) ([]string, error) {
	db, _, err := m.readBreakoutDB(ctx)
	if err != nil {
		return nil, err
	}
	var changed []string
	for _, r := range requests {
		if err := validateBreakoutRequest(r); err != nil {
			return nil, err
		}
		if db["BREAKOUT_CFG|"+r.Port]["brkout_mode"] != r.Mode {
			changed = append(changed, r.Port)
		}
	}
	slices.Sort(changed)
	return changed, nil
}

// ObservePortBreakout reads whether the switch has the requested breakout: its
// mode and exactly the ports of that mode on the parent's lanes. The speed of
// the ports is not compared, because a generation may set it. childAdminState
// is not either: it is for the ports a breakout creates, not for present ones.
func (m *SonicBackend) ObservePortBreakout(ctx context.Context, r swtypes.PortBreakoutRequest) (*swtypes.NetworkResult, error) {
	if err := validateBreakoutRequest(r); err != nil {
		return nil, err
	}
	db, _, err := m.readBreakoutDB(ctx)
	if err != nil {
		return nil, err
	}
	out := &swtypes.NetworkResult{Exists: db["BREAKOUT_CFG|"+r.Port] != nil}
	p, err := m.breakoutCapability(ctx, r.Port, db)
	if err != nil {
		return nil, fmt.Errorf("the breakout of %s cannot be checked: %w", r.Port, err)
	}
	if p.Modes[r.Mode] == nil {
		out.Message = fmt.Sprintf("the platform does not offer the mode %s for %s", r.Mode, r.Port)
		return out, nil
	}
	var problems []string
	if err := breakoutLayoutMatches(db, p, r.Mode); err != nil {
		problems = append(problems, err.Error())
	}
	out.ConfigurationVerified = len(problems) == 0
	if err := m.checkBreakoutRuntime(ctx, p, breakoutTarget(db, p)); err != nil {
		problems = append(problems, "not in effect: "+err.Error())
	} else {
		out.RuntimeVerified = out.ConfigurationVerified
	}
	if saved, err := m.savedBreakoutRows(); err != nil {
		problems = append(problems, err.Error())
	} else if err := breakoutLayoutMatches(saved, p, r.Mode); err != nil {
		problems = append(problems, "not saved: "+err.Error())
	} else {
		out.PersistenceVerified = out.ConfigurationVerified
	}
	out.Message = strings.Join(problems, "; ")
	return out, nil
}

func (m *SonicBackend) savedBreakoutRows() (vlanChangeDB, error) {
	data, err := m.savedConfigFile()
	if err != nil {
		return nil, savedConfigError(err)
	}
	return breakoutSavedRows(data)
}
