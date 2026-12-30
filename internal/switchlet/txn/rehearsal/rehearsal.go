// SPDX-License-Identifier: Apache-2.0

// Package rehearsal lets a rollback watchdog show that it can roll back, before
// it is installed. The artifact supervisor prepares a transaction journal in a
// scratch directory: one generation that wrote every table group and was not
// confirmed before its deadline. The new watchdog runs one pass over it. The
// supervisor then checks the result itself; it does not rely on what the
// watchdog says.
//
// The table groups of the scratch journal have the names of the real ones, but
// each holds one file in the scratch directory. A rehearsal changes nothing on
// the switch.
package rehearsal

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn"
)

// Protocol names the rehearsal. Prepare and Run use it, so it is compiled into
// every watchdog that can rehearse. The supervisor refuses a watchdog without
// it: that program would ignore the rehearsal or make a real pass.
const Protocol = "SONIC-WATCHDOG-REHEARSAL-V1"

const (
	protocolFile = "protocol"
	journalDir   = "journal"
	// overdue is how long ago the prepared generation started. It is longer
	// than the deadline and the grace of the watchdog together.
	overdue = 10 * time.Minute
)

// group is a table group that consists of one file.
type group struct{ dir, name string }

func (g group) file() string { return filepath.Join(g.dir, "group-"+g.name) }

func (g group) Name() string                             { return g.name }
func (g group) Deadline() time.Duration                  { return 0 }
func (g group) Snapshot(context.Context) ([]byte, error) { return os.ReadFile(g.file()) }
func (g group) Restore(_ context.Context, snapshot []byte) error {
	return os.WriteFile(g.file(), snapshot, 0o600)
}
func (g group) Persist(context.Context) error {
	return fmt.Errorf("a rehearsal saves nothing")
}

func (g group) before() string { return "saved " + g.name }

func fileGroups(dir string, names []string) []txn.Group {
	out := make([]txn.Group, 0, len(names))
	for _, name := range names {
		out = append(out, group{dir, name})
	}
	return out
}

// earlier is the boot clock, set back.
type earlier struct{}

func (earlier) Now() (txn.BootTime, error) {
	now, err := txn.SystemClock{}.Now()
	now.Seconds -= overdue.Seconds()
	return now, err
}

// Prepare creates the scratch directory dir, which must not exist, with a
// generation that wrote every one of groups and that a watchdog has to roll
// back.
func Prepare(ctx context.Context, dir string, groups []string) error {
	journal := filepath.Join(dir, journalDir)
	for _, d := range []string{dir, journal} {
		if err := os.Mkdir(d, 0o700); err != nil {
			return fmt.Errorf("rehearsal directory: %w", err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, protocolFile), []byte(Protocol), 0o600); err != nil {
		return err
	}
	write := func(value func(group) string) error {
		for _, name := range groups {
			g := group{dir, name}
			if err := os.WriteFile(g.file(), []byte(value(g)), 0o600); err != nil {
				return err
			}
		}
		return nil
	}
	if err := write(group.before); err != nil {
		return err
	}
	e, err := txn.Open(journal, fileGroups(dir, groups), txn.Options{Clock: earlier{}, ConfirmSettle: -1, Logf: func(string, ...any) {}})
	if err != nil {
		return err
	}
	if err := e.Recover(ctx); err != nil {
		return err
	}
	r, err := e.Apply(ctx, txn.Plan{
		Generation: txn.Generation{UID: "rehearsal", Number: 1, Digest: strings.Repeat("0", 64)},
		Groups:     groups,
		Apply:      func(context.Context) error { return write(func(g group) string { return "changed " + g.name }) },
		Verify:     func(context.Context) error { return nil },
	}, "rehearsal")
	if err != nil {
		return err
	}
	if r.Outcome != txn.OutcomeAwaitingConfirmation {
		return fmt.Errorf("the rehearsal journal is %s: %s", r.Outcome, r.Reason)
	}
	return nil
}

// Run is the watchdog's part: one pass over the journal in dir. real are the
// table groups that the watchdog restores on this switch. Only their names are
// used: the journal is refused if it holds a group that is not among them.
func Run(ctx context.Context, dir string, real []txn.Group) error {
	protocol, err := os.ReadFile(filepath.Join(dir, protocolFile))
	if err != nil {
		return fmt.Errorf("rehearsal directory: %w", err)
	}
	if string(protocol) != Protocol {
		return fmt.Errorf("the rehearsal in %s is for another protocol than %s", dir, Protocol)
	}
	names := make([]string, 0, len(real))
	for _, g := range real {
		names = append(names, g.Name())
	}
	e, err := txn.Open(filepath.Join(dir, journalDir), fileGroups(dir, names), txn.Options{})
	if err != nil {
		return err
	}
	done, err := e.Watch(ctx)
	if err != nil {
		return err
	}
	if !done {
		return fmt.Errorf("the pass did not roll back the overdue generation")
	}
	return nil
}

// Check is the supervisor's verdict on the pass over dir: the generation is
// gone from the journal, every group is back to its saved value, and the
// heartbeat covers all of them.
func Check(dir string, groups []string) error {
	journal := filepath.Join(dir, journalDir)
	entry, err := txn.InFlight(journal)
	if err != nil {
		return err
	}
	if entry != nil {
		return fmt.Errorf("the overdue generation is still in the journal")
	}
	for _, name := range groups {
		g := group{dir, name}
		data, err := os.ReadFile(g.file())
		if err != nil {
			return err
		}
		if string(data) != g.before() {
			return fmt.Errorf("table group %s was not restored", name)
		}
	}
	hb, err := txn.ReadHeartbeat(journal)
	if err != nil {
		return err
	}
	for _, name := range groups {
		if !slices.Contains(hb.Groups, name) {
			return fmt.Errorf("the heartbeat does not cover table group %s", name)
		}
	}
	return nil
}
