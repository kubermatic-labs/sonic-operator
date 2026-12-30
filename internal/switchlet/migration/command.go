// SPDX-License-Identifier: Apache-2.0

package migration

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
)

const usage = `Usage: sonic-operator-switchlet migrate check|run|restore [--allow-unsaved]

Moves a switch from sonic-operator-agent ` + FromVersion + ` to the switchlet without
reinstalling SONiC. Run it as root on the switch. It never writes CONFIG_DB or
/etc/sonic/config_db.json, and every command can be repeated after an interruption.

  check    say whether the switch can be migrated; changes nothing
  run      stop the old agent, archive it in ` + StateDir + `
           and take it off the switch; or continue an interrupted run
  restore  put the old agent back; possible until the switch has enrolled again

  --allow-unsaved  (check, run) accept a running configuration that differs
                   from the saved one`

// Requested reports whether the program was started for a migration.
func Requested(args []string) bool { return len(args) > 1 && args[1] == "migrate" }

// Main runs the command line args, without the program name and "migrate", and
// returns the exit status: 0 for success, 1 for a refusal or a failure, 2 for a
// wrong command line.
func Main(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 1 && slices.Contains([]string{"-h", "--help", "help"}, args[0]) {
		_, _ = fmt.Fprintln(stdout, usage)
		return 0
	}
	m := New(stdout)
	commands := map[string]func(context.Context) error{"check": m.Check, "run": m.Migrate, "restore": m.Restore}
	var command func(context.Context) error
	if len(args) > 0 {
		command = commands[args[0]]
	}
	if command != nil && len(args) == 2 && args[0] != "restore" && args[1] == "--allow-unsaved" {
		m.AllowUnsaved = true
		args = args[:1]
	}
	if command == nil || len(args) != 1 {
		_, _ = fmt.Fprintln(stderr, usage)
		return 2
	}
	err := error(nil)
	if os.Geteuid() != 0 {
		err = errors.New("the migration needs root")
	} else {
		err = command(ctx)
	}
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "sonic-operator: %v\n", err)
		return 1
	}
	return 0
}
