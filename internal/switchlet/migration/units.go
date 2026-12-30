// SPDX-License-Identifier: Apache-2.0

package migration

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

func (m *Migration) systemctl(ctx context.Context, args ...string) error {
	m.before("systemctl " + strings.Join(args, " "))
	if _, err := m.Run(ctx, "systemctl", args...); err != nil {
		message := err.Error()
		var exit *exec.ExitError
		if errors.As(err, &exit) && len(exit.Stderr) > 0 {
			message = strings.TrimSpace(string(exit.Stderr))
		}
		return fmt.Errorf("systemctl %s failed: %s", strings.Join(args, " "), message)
	}
	return nil
}

func (m *Migration) properties(ctx context.Context, unit string) (map[string]string, error) {
	out, err := m.Run(ctx, "systemctl", "show", "--property=ActiveState,UnitFileState,MainPID", unit)
	if err != nil {
		return nil, fmt.Errorf("cannot read the state of %s (systemctl show): %w", unit, err)
	}
	props := map[string]string{}
	for line := range strings.Lines(string(out)) {
		if k, v, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
			props[k] = v
		}
	}
	if props["ActiveState"] == "" {
		return nil, fmt.Errorf("cannot read the state of %s: systemctl show printed no ActiveState", unit)
	}
	return props, nil
}

// unitEnabled is the UnitFileState of a unit that starts at boot.
const unitEnabled = "enabled"

func running(activeState string) bool { return activeState != "inactive" && activeState != "failed" }

// unitStates records how the units of the old agent have to be started again.
func (m *Migration) unitStates(ctx context.Context) ([]unitState, error) {
	var out []unitState
	for _, unit := range []string{recoveryTimer, supervisorUnit, agentUnit} {
		if !m.exists(unitDir + unit) {
			continue
		}
		props, err := m.properties(ctx, unit)
		if err != nil {
			return nil, err
		}
		switch props["UnitFileState"] {
		case unitEnabled, "disabled":
		default:
			return nil, fmt.Errorf("%s is %q, neither enabled nor disabled", unit, props["UnitFileState"])
		}
		out = append(out, unitState{Name: unit, Enabled: props["UnitFileState"] == unitEnabled, Active: running(props["ActiveState"])})
	}
	return out, nil
}

// stop stops the units that have a unit file, in this order. After the timer it
// waits for a pass of the rollback watchdog to end instead of killing it.
func (m *Migration) stop(ctx context.Context, units []string) error {
	for _, unit := range units {
		if !m.exists(unitDir + unit) {
			continue
		}
		if err := m.systemctl(ctx, "stop", unit); err != nil {
			return err
		}
	}
	if !slices.Contains(units, recoveryTimer) {
		return nil
	}
	for range 60 {
		props, err := m.properties(ctx, recoveryUnit)
		if err != nil {
			return err
		}
		if !running(props["ActiveState"]) {
			return nil
		}
		m.Sleep(time.Second)
	}
	return fmt.Errorf("a pass of %s does not end within a minute; see journalctl -u %s", recoveryUnit, recoveryUnit)
}

func (m *Migration) disable(ctx context.Context, units []string) error {
	for _, unit := range units {
		if !m.exists(unitDir + unit) {
			continue
		}
		if err := m.systemctl(ctx, "disable", unit); err != nil {
			return err
		}
	}
	return nil
}

func (m *Migration) startRecorded(ctx context.Context, st *state) error {
	for _, u := range st.Units {
		if u.Enabled {
			if err := m.systemctl(ctx, "enable", u.Name); err != nil {
				return err
			}
		}
		if u.Active {
			if err := m.systemctl(ctx, "start", u.Name); err != nil {
				return err
			}
		}
	}
	for _, u := range st.Units {
		if !u.Active {
			continue
		}
		props, err := m.properties(ctx, u.Name)
		if err != nil {
			return err
		}
		if !running(props["ActiveState"]) {
			return fmt.Errorf("%s does not stay up; see journalctl -u %s", u.Name, u.Name)
		}
	}
	return nil
}

// stopped refuses if somebody started the old agent in the middle of a migration.
func (m *Migration) stopped(ctx context.Context) error {
	for _, unit := range []string{supervisorUnit, agentUnit, recoveryTimer, recoveryUnit} {
		props, err := m.properties(ctx, unit)
		if err != nil {
			return err
		}
		if running(props["ActiveState"]) {
			return fmt.Errorf("%s runs, although the migration stopped it: somebody started it. Nothing was changed now; stop it with 'systemctl stop %s'", unit, unit)
		}
	}
	return nil
}

// stopNew stops what the ZTP script installed after the migration, unless that
// switchlet has enrolled: then it manages the switch, and what it applied is not
// known to the old agent.
func (m *Migration) stopNew(ctx context.Context) error {
	if err := m.oldAgentIsBack(); err != nil {
		return err
	}
	if err := m.enrolled(); err != nil {
		return err
	}
	var active []string
	for _, unit := range []string{recoveryTimer, supervisorUnit, switchletUnit} {
		if !m.exists(unitDir + unit) {
			continue
		}
		props, err := m.properties(ctx, unit)
		if err != nil {
			return err
		}
		if running(props["ActiveState"]) {
			active = append(active, unit)
		}
	}
	err := m.stop(ctx, []string{supervisorUnit, switchletUnit, recoveryTimer})
	if err == nil {
		err = m.enrolled()
	}
	if err == nil {
		return nil
	}
	for _, unit := range active {
		if e := m.systemctl(ctx, "start", unit); e != nil {
			err = fmt.Errorf("%w; and %w: start it by hand", err, e)
		}
	}
	return err
}

func hasCertificate(clientFile []byte) bool {
	return bytes.Contains(clientFile, []byte("-----BEGIN CERTIFICATE-----"))
}

// switchletEnrolled reports whether the new switchlet manages this switch, as the
// guard of the ZTP script sees it.
func (m *Migration) switchletEnrolled() bool {
	data, err := m.readPrivate(clientFile)
	return err == nil && hasCertificate(data) && m.exists(unitDir+switchletUnit)
}

func (m *Migration) enrolled() error {
	const why = ". The switch belongs to the new switchlet now, and the old agent knows nothing of what it applied. Nothing was changed; to go back, reinstall SONiC through ONIE"
	// The file holds only the key until the certificate is issued.
	data, err := m.readPrivate(clientFile)
	if err != nil {
		return fmt.Errorf("whether the switch has enrolled since the migration is unknown: %w%s", err, why)
	}
	if hasCertificate(data) {
		return fmt.Errorf("the switch has enrolled since the migration (%s holds a certificate)%s", clientFile, why)
	}
	path := ownershipDir + "/ownership.json"
	data, err = m.readPrivate(path)
	if err != nil {
		return fmt.Errorf("whether the new switchlet applied anything is unknown: %w%s", err, why)
	}
	if data != nil {
		var record struct {
			Claims []json.RawMessage `json:"claims"`
		}
		if err := json.Unmarshal(data, &record); err != nil || len(record.Claims) > 0 {
			return fmt.Errorf("the new switchlet has applied configuration (%s)%s", path, why)
		}
	}
	if problems := m.openWork(); len(problems) > 0 {
		return fmt.Errorf("the new switchlet has work in flight: %s%s", strings.Join(problems, "; "), why)
	}
	return nil
}

// otherAgents lists processes of the old agent that its unit did not start, such
// as one in a container of spec.containers.
func (m *Migration) otherAgents(ctx context.Context) ([]string, error) {
	props, err := m.properties(ctx, agentUnit)
	if err != nil {
		return nil, err
	}
	procs, err := os.ReadDir(m.p("/proc"))
	if err != nil {
		return nil, fmt.Errorf("cannot list the processes of the switch: %w", unwrapPath(err))
	}
	var out []string
	for _, p := range procs {
		if strings.Trim(p.Name(), "0123456789") != "" || p.Name() == props["MainPID"] {
			continue
		}
		dir := m.p("/proc/" + p.Name())
		// A process that ended in between, or a kernel thread, has neither.
		cmdline, _ := os.ReadFile(filepath.Join(dir, "cmdline"))
		exe, _ := os.Readlink(filepath.Join(dir, "exe"))
		argv0, _, _ := strings.Cut(string(cmdline), "\x00")
		for _, name := range []string{filepath.Base(argv0), filepath.Base(strings.TrimSuffix(exe, " (deleted)"))} {
			if name == filepath.Base(AgentBinary) || name == "switch-agent-server" {
				out = append(out, fmt.Sprintf("process %s (%s) is an agent that %s did not start: remove its container from spec.containers of the Switch and from the switch, or stop it", p.Name(), name, agentUnit))
				break
			}
		}
	}
	return out, nil
}

// hostWork lists the transient units the agent runs host commands in.
func (m *Migration) hostWork(ctx context.Context) ([]string, error) {
	out, err := m.Run(ctx, "systemctl", "list-units", "--all", "--full", "--plain", "--no-legend", "sonic-operator-host-*")
	if err != nil {
		return nil, fmt.Errorf("cannot list the units of the switch (systemctl list-units): %w", err)
	}
	var units []string
	for line := range strings.Lines(string(out)) {
		f := strings.Fields(line)
		if len(f) > 0 && !slices.Contains([]string{recoveryUnit, recoveryTimer}, f[0]) {
			units = append(units, f[0]+" still runs for the agent; see journalctl -u "+f[0]+", and run this again once it ended")
		}
	}
	return units, nil
}

// busy lists what is in flight once the agent is stopped. The transient units
// end by themselves within their own timeout, so they are waited for.
func (m *Migration) busy(ctx context.Context) []string {
	var units []string
	var err error
	for range 60 {
		if units, err = m.hostWork(ctx); err != nil || len(units) == 0 {
			break
		}
		m.Sleep(time.Second)
	}
	if err != nil {
		units = []string{err.Error()}
	}
	return slices.Concat(units, m.inFlight(ctx))
}

// inFlight lists the unfinished work of the agent, and agents that its unit did
// not start.
func (m *Migration) inFlight(ctx context.Context) []string {
	problems := m.openWork()
	found, err := m.otherAgents(ctx)
	if err != nil {
		problems = append(problems, err.Error())
	}
	return append(problems, found...)
}
