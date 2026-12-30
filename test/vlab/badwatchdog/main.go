// SPDX-License-Identifier: Apache-2.0

// Command badwatchdog is a rollback watchdog that does not work, for the lab
// scenario 098-watchdog-upgrade: it passes the rehearsal, so it is installed, and
// every pass fails.
package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn/rehearsal"
)

// group is a table group of the rehearsal, which uses only its name.
type group struct{ name string }

func (g group) Name() string                             { return g.name }
func (g group) Deadline() time.Duration                  { return 0 }
func (g group) Snapshot(context.Context) ([]byte, error) { return nil, fmt.Errorf("not a real group") }
func (g group) Restore(context.Context, []byte) error    { return fmt.Errorf("not a real group") }
func (g group) Persist(context.Context) error            { return fmt.Errorf("not a real group") }

func main() {
	if len(os.Args) == 2 {
		if dir, ok := strings.CutPrefix(os.Args[1], "--rehearse="); ok {
			files, err := filepath.Glob(filepath.Join(dir, "group-*"))
			groups := make([]txn.Group, 0, len(files))
			for _, f := range files {
				groups = append(groups, group{strings.TrimPrefix(filepath.Base(f), "group-")})
			}
			if err == nil {
				err = rehearsal.Run(context.Background(), dir, groups)
			}
			if err == nil {
				return
			}
			fmt.Fprintln(os.Stderr, err)
		}
	}
	fmt.Fprintln(os.Stderr, "this watchdog does not work")
	os.Exit(1)
}
