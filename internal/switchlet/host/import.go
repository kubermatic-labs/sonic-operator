// SPDX-License-Identifier: Apache-2.0

package host

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
)

// importSNMPTables are the tables whose keys and fields can be credentials.
var importSNMPTables = []string{"SNMP", "SNMP_COMMUNITY", "SNMP_USER"}

// SystemUnchanged returns nil when applying s would leave CONFIG_DB as it is
// in db, the way a System request computes its change. The error names what
// would change, without values and without anything of the SNMP tables.
func SystemUnchanged(db Database, s System) error {
	after, err := systemDatabase(db, s)
	if errors.Is(err, ErrInvalid) {
		return errors.New("a value is outside what a SwitchSystem accepts")
	}
	if err != nil {
		return errors.New("the switchlet does not manage these settings, or has no field for one of them")
	}
	return unchanged(db, after, systemTables(s)...)
}

// DeclaredTables returns the tables that q replaces, as they are after it.
func DeclaredTables(db Database, q Request) (Database, error) {
	var after Database
	var err error
	tables := []string{"MGMT_INTERFACE"}
	switch {
	case q.System != nil:
		after, err = systemDatabase(db, *q.System)
		tables = systemTables(*q.System)
	case q.Management != nil:
		after, err = managementDatabase(db, *q.Management)
	default:
		err = ErrInvalid
	}
	if err != nil {
		return nil, err
	}
	out := Database{}
	for _, table := range tables {
		out[table] = after[table]
	}
	return out, nil
}

// ManagementUnchanged is SystemUnchanged for a Management request.
func ManagementUnchanged(db Database, m Management) error {
	after, err := managementDatabase(db, m)
	if errors.Is(err, ErrInvalid) {
		return errors.New("an address or gateway is outside what a SwitchManagement accepts")
	}
	if err != nil {
		return errors.New("a row has a field that a SwitchManagement cannot express")
	}
	return unchanged(db, after, "MGMT_INTERFACE")
}

func unchanged(db, after Database, tables ...string) error {
	if scopedEqual(db, after, tables...) {
		return nil
	}
	var changes []string
	for _, table := range tables {
		if scopedEqual(db, after, table) {
			continue
		}
		if slices.Contains(importSNMPTables, table) {
			changes = append(changes, table)
			continue
		}
		keys := map[string]bool{}
		for key := range db[table] {
			keys[key] = true
		}
		for key := range after[table] {
			keys[key] = true
		}
		for _, key := range slices.Sorted(maps.Keys(keys)) {
			fields := map[string]bool{}
			for f, v := range db[table][key] {
				if got, ok := after[table][key][f]; !ok || got != v {
					fields[f] = true
				}
			}
			for f, v := range after[table][key] {
				if got, ok := db[table][key][f]; !ok || got != v {
					fields[f] = true
				}
			}
			if len(fields) > 0 {
				changes = append(changes, fmt.Sprintf("%s|%s (%s)", table, key, strings.Join(slices.Sorted(maps.Keys(fields)), ", ")))
			}
		}
	}
	return fmt.Errorf("it would change %s", strings.Join(changes, ", "))
}

// Accepts returns nil when the switch would accept the settings of q, by the
// checks of Validate that change nothing: the programs, the host profile, the
// templates and the current state. CONFIG_DB alone does not tell, and one
// refused host setting rolls back the whole generation. The error carries no
// value.
func (n *Native) Accepts(ctx context.Context, q Request) error {
	if _, err := n.read(profileFile); errors.Is(err, os.ErrNotExist) && (q.System == nil || needsProfile(*q.System)) {
		return fmt.Errorf("the switch would refuse it, because it has no host profile (%s)", profileFile)
	}
	need, snmp := n.neededPrograms(q.Kind, q.System)
	if err := n.requirePrograms(ctx, need, snmp); err != nil {
		if errors.Is(err, ErrProgramsMissing) {
			return fmt.Errorf("the switch would refuse it: %w", err)
		}
		return errors.New("the switch would refuse it: the switchlet cannot check which programs the switch has")
	}
	if err := n.validateState(ctx, q); errors.Is(err, ErrServices) {
		return fmt.Errorf("the switch would refuse it: %w", err)
	} else if err != nil {
		return fmt.Errorf("the switch would refuse it: its host profile (%s) does not cover these settings, or the image, the templates or the current state do not match it", profileFile)
	}
	return nil
}

// ImportManagement returns the management interface's addresses in db.
func ImportManagement(db Database) Management {
	m, _ := managementFromDB(db, "")
	return m
}

// ReadMakeStep returns what the switchlet's chrony drop-in declares, nil
// when there is none. A drop-in it did not write itself is an error.
func (n *Native) ReadMakeStep() (*NTPMakeStep, error) {
	b, err := n.read(chronyStepFile)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("%s cannot be read", chronyStepFile)
	}
	m := &NTPMakeStep{}
	for line := range strings.Lines(string(b)) {
		if _, err := fmt.Sscanf(line, "makestep %d %d", &m.ThresholdSeconds, &m.Limit); err == nil {
			break
		}
	}
	if !bytes.Equal(b, chronyStepContent(m)) {
		return nil, fmt.Errorf("%s is not as the switchlet writes it", chronyStepFile)
	}
	return m, nil
}
