// SPDX-License-Identifier: Apache-2.0

package migration

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

// problems lists everything that keeps the old agent from being migrated.
func (m *Migration) problems(ctx context.Context) []string {
	if !m.exists(AgentUnitFile) && !m.exists(AgentBinary) && m.exists(LeftoverDir) && !m.switchletEnrolled() {
		return []string{LeftoverDir + " is from sonic-operator-agent " + FromVersion + ", but its unit and binary are not on this SONiC image: the image was changed while the old agent managed the switch, or SONiC was installed again and /host was kept. " +
			"Do not remove single files to get on: the journals of the old agent are still on /host. Boot the image that has the old agent ('sonic-installer list', 'sonic-installer set-default <image>', reboot) and migrate there, or reinstall SONiC through ONIE (docs/usage/provisioning.md, 'If the SONiC image changes')"}
	}
	if !m.exists(AgentUnitFile) && !m.exists(AgentBinary) {
		return []string{"there is no sonic-operator-agent on this switch: " + AgentUnitFile + " and " + AgentBinary + " do not exist"}
	}
	problems := slices.Concat(m.unknownNames(), m.wrongItems())
	if len(problems) > 0 {
		// Without these, the rest would only fail for the same reason.
		return problems
	}
	problems = slices.Concat(m.wrongUnit(), m.wrongRecovery(), m.wrongVersion(ctx), m.inFlight(ctx))
	if err := m.space(); err != nil {
		problems = append(problems, err.Error())
	}
	return problems
}

func (m *Migration) unknownNames() []string {
	var out []string
	for _, glob := range nameGlobs {
		found, err := filepath.Glob(m.p(glob))
		if err != nil {
			out = append(out, fmt.Sprintf("cannot search for %s: %v", glob, err))
		}
		for _, file := range found {
			path := "/" + strings.TrimPrefix(strings.TrimPrefix(file, m.Root), "/")
			switch {
			case isKnown(path):
			case slices.Contains(newNames, path):
				out = append(out, path+" is from a later release: the switchlet is installed next to the old agent. If you put the migration command there, move it to another directory; otherwise reinstall SONiC through ONIE")
			case path == "/host/sonic-operator-host-bootstrap" || path == "/host/sonic-operator-artifact-bootstrap":
				out = append(out, path+" exists: the agent was installed over push delivery, not by the ZTP script, which this migration does not cover. Reinstall SONiC through ONIE")
			default:
				out = append(out, path+" is not known to come from "+FromVersion+". Find out what it is, and move it off the switch if nothing needs it")
			}
		}
	}
	return out
}

func (m *Migration) wrongItems() []string {
	var out []string
	for _, i := range items {
		info, err := os.Lstat(m.p(i.path))
		switch {
		case errors.Is(err, fs.ErrNotExist):
			if i.required {
				out = append(out, i.path+" does not exist: the installation by the ZTP script of "+FromVersion+" is not complete. Run that script again, or reinstall SONiC through ONIE")
			}
		case err != nil:
			out = append(out, fmt.Sprintf("cannot read %s: %v", i.path, unwrapPath(err)))
		case info.Mode()&fs.ModeType != 0 && !info.IsDir():
			out = append(out, i.path+" is neither a file nor a directory; the ZTP script did not install it")
		}
	}
	return out
}

// execStart returns the arguments of the agent's unit.
func (m *Migration) execStart() ([]string, error) {
	data, err := os.ReadFile(m.p(AgentUnitFile))
	if err != nil {
		return nil, fmt.Errorf("cannot read %s: %w", AgentUnitFile, unwrapPath(err))
	}
	var args []string
	for line := range strings.Lines(string(data)) {
		if rest, ok := strings.CutPrefix(line, "ExecStart="); ok {
			if args != nil {
				return nil, fmt.Errorf("%s has more than one ExecStart", AgentUnitFile)
			}
			args = strings.Fields(rest)
		}
	}
	if len(args) == 0 || args[0] != AgentBinary {
		return nil, fmt.Errorf("%s does not start %s", AgentUnitFile, AgentBinary)
	}
	return args[1:], nil
}

func (m *Migration) serial() string {
	args, _ := m.execStart()
	for _, a := range args {
		if v, ok := strings.CutPrefix(a, "--switchlet-serial-number="); ok {
			return v
		}
	}
	return ""
}

// wrongUnit checks that the agent runs as switchlet and keeps its state where
// this package looks for it.
func (m *Migration) wrongUnit() []string {
	args, err := m.execStart()
	if err != nil {
		return []string{err.Error()}
	}
	var out []string
	flags := map[string]string{}
	for _, a := range args {
		name, value, set := strings.Cut(strings.TrimLeft(a, "-"), "=")
		if !set {
			value = "true"
		}
		if _, twice := flags[name]; twice || !strings.HasPrefix(a, "-") {
			out = append(out, fmt.Sprintf("%s starts the agent with the unexpected argument %s", AgentUnitFile, a))
		}
		flags[name] = value
	}
	if flags["switchlet"] != "true" {
		out = append(out, AgentUnitFile+" does not run the agent as switchlet: the switch is managed by push delivery, which this migration does not cover. Reinstall SONiC through ONIE")
	}
	for _, name := range slices.Sorted(maps.Keys(oldFlags)) {
		if flags[name] != oldFlags[name] {
			out = append(out, fmt.Sprintf("%s has --%s=%s, and the ZTP script of %s writes %s: the state of the agent is somewhere else. Reinstall SONiC through ONIE", AgentUnitFile, name, flags[name], FromVersion, oldFlags[name]))
		}
	}
	for _, name := range slices.Sorted(maps.Keys(optionalOldFlags)) {
		if v, set := flags[name]; set && v != optionalOldFlags[name] {
			out = append(out, fmt.Sprintf("%s has --%s=%s, want %s", AgentUnitFile, name, v, optionalOldFlags[name]))
		}
	}
	dropIns, err := filepath.Glob(m.p(AgentUnitFile + ".d/*.conf"))
	if err != nil {
		out = append(out, err.Error())
	}
	for _, file := range dropIns {
		name := AgentUnitFile + ".d/" + filepath.Base(file)
		data, err := os.ReadFile(file)
		if err != nil {
			out = append(out, fmt.Sprintf("cannot read %s: %v", name, unwrapPath(err)))
		}
		for line := range strings.Lines(string(data)) {
			if key, _, _ := strings.Cut(line, "="); strings.TrimSpace(key) == "ExecStart" {
				out = append(out, name+" changes ExecStart: how the agent runs is unknown. Remove the drop-in, run systemctl daemon-reload and restart the agent")
			}
		}
	}
	return out
}

func (m *Migration) wrongRecovery() []string {
	data, err := m.readPrivate(recoveryConfig)
	if err != nil {
		return []string{err.Error()}
	}
	var have oldRecoveryConfig
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(&have); err != nil || have != wantRecoveryConfig {
		return []string{recoveryConfig + " is not the one the ZTP script of " + FromVersion + " writes: the rollback watchdog may watch other journals. Run that script again, or reinstall SONiC through ONIE"}
	}
	return nil
}

func (m *Migration) wrongVersion(ctx context.Context) []string {
	var out []string
	for _, path := range []string{AgentBinary, recoveryBinary} {
		data, err := m.Run(ctx, m.p(path), "--version")
		f := strings.Fields(string(data))
		if err != nil || len(f) < 2 || f[0] != filepath.Base(path) {
			out = append(out, fmt.Sprintf("%s does not print its version (--version), so it is not known to be %s", path, FromVersion))
		} else if f[1] != FromVersion {
			out = append(out, fmt.Sprintf("%s is version %s, and this migration knows only %s. Upgrade the old agent to that release first, or reinstall SONiC through ONIE", path, f[1], FromVersion))
		}
	}
	return out
}

// spareSpace is left free on /host, where the image and the journals are.
const spareSpace = 64 << 20

func (m *Migration) space() error {
	var need int64
	for _, i := range items {
		err := filepath.WalkDir(m.p(i.path), func(_ string, d fs.DirEntry, err error) error {
			if err != nil {
				if errors.Is(err, fs.ErrNotExist) {
					return nil
				}
				return err
			}
			info, err := d.Info()
			if err == nil && info.Mode().IsRegular() {
				need += info.Size()
			}
			return err
		})
		if err != nil {
			return fmt.Errorf("cannot read %s: %w", i.path, unwrapPath(err))
		}
	}
	var fsys syscall.Statfs_t
	if err := statfs(m.p(filepath.Dir(StateDir)), &fsys); err != nil {
		return fmt.Errorf("cannot read the free space of %s: %w", filepath.Dir(StateDir), err)
	}
	if free := int64(fsys.Bavail) * fsys.Bsize; free < need+spareSpace {
		return fmt.Errorf("the archive needs %d MiB on %s, and only %d MiB are free: free some space, for example with sonic-installer cleanup", (need+spareSpace)>>20+1, filepath.Dir(StateDir), free>>20)
	}
	return nil
}

// savedProblem compares the running with the saved configuration. The migration
// changes neither, but the switch would lose what is not saved at its next boot,
// and the new switchlet would then find something else than the old agent left.
func (m *Migration) savedProblem(ctx context.Context) error {
	if m.AllowUnsaved {
		m.logf("Not comparing the running with the saved configuration (--allow-unsaved).")
		return nil
	}
	out, err := m.Run(ctx, "sonic-cfggen", "-d", "--print-data")
	if err != nil {
		return fmt.Errorf("cannot read the running configuration (sonic-cfggen -d --print-data): %w", err)
	}
	live, err := rows(out)
	if err != nil {
		return fmt.Errorf("cannot read the running configuration (sonic-cfggen -d --print-data): %w", err)
	}
	data, err := os.ReadFile(m.p(savedConfig))
	if err != nil {
		return fmt.Errorf("cannot read the saved configuration %s: %w", savedConfig, unwrapPath(err))
	}
	saved, err := rows(data)
	if err != nil {
		return fmt.Errorf("cannot read the saved configuration %s: %w", savedConfig, err)
	}
	differ := map[string]bool{}
	for _, pair := range [][2]map[string]string{{live, saved}, {saved, live}} {
		for key, value := range pair[0] {
			if other, ok := pair[1][key]; !ok || other != value {
				// The key of this table is the secret itself.
				if strings.HasPrefix(key, "SNMP_COMMUNITY|") {
					key = "SNMP_COMMUNITY|(not shown)"
				}
				differ[key] = true
			}
		}
	}
	if len(differ) == 0 {
		return nil
	}
	keys := slices.Sorted(maps.Keys(differ))
	more := ""
	if len(keys) > 20 {
		more = fmt.Sprintf(" and %d more", len(keys)-20)
		keys = keys[:20]
	}
	return fmt.Errorf("the running configuration differs from %s in %s%s: a reboot would change the switch. Save it (config save -y) or undo the change, or pass --allow-unsaved if the difference is meant to stay",
		savedConfig, strings.Join(keys, ", "), more)
}

// rows flattens a CONFIG_DB in JSON to its rows. Numbers and strings of the same
// text are equal: the database has only strings.
func rows(data []byte) (map[string]string, error) {
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	var tables map[string]map[string]map[string]any
	if err := d.Decode(&tables); err != nil {
		return nil, fmt.Errorf("it is not a CONFIG_DB in JSON")
	}
	if len(tables) == 0 {
		return nil, fmt.Errorf("it is empty")
	}
	out := map[string]string{}
	for table, keys := range tables {
		for key, fields := range keys {
			text := make(map[string]any, len(fields))
			for field, value := range fields {
				if list, ok := value.([]any); ok {
					texts := make([]string, len(list))
					for i, v := range list {
						texts[i] = fmt.Sprint(v)
					}
					text[field] = texts
				} else {
					text[field] = fmt.Sprint(value)
				}
			}
			row, err := json.Marshal(text)
			if err != nil {
				return nil, err
			}
			out[table+"|"+key] = string(row)
		}
	}
	return out, nil
}
