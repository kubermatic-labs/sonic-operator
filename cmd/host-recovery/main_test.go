// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"os"
	"slices"
	"testing"

	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/host"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/server"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/sonic"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn"
)

// configDB stands for the backend, which needs a switch. Both binaries take
// the CONFIG_DB groups from the same method of it.
type configDB struct{}

type namedGroup struct {
	txn.Group
	name string
}

func (g namedGroup) Name() string { return g.name }

func (configDB) TransactionGroups(string) ([]txn.Group, error) {
	return []txn.Group{namedGroup{name: sonic.NetworkTableGroup}, namedGroup{name: sonic.BreakoutTableGroup}}, nil
}

// The watchdog can restore exactly what the switchlet can write. A table group
// that is registered in only one of the two binaries fails here.
func TestWatchdogHasTheGroupsOfTheSwitchlet(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	h, err := host.NewEngine(dir, &host.Native{WithTransactionLocks: func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) }})
	if err != nil {
		t.Fatal(err)
	}
	watchdog, err := transactionGroups(dir, configDB{}, h)
	if err != nil {
		t.Fatal(err)
	}
	switchlet, err := server.TransactionGroups(configDB{}, dir, func(context.Context) (*host.Engine, error) { return h, nil })
	if err != nil {
		t.Fatal(err)
	}
	names := func(groups []txn.Group) []string {
		var out []string
		for _, g := range groups {
			out = append(out, g.Name())
		}
		slices.Sort(out)
		return out
	}
	want := []string{sonic.BreakoutTableGroup, host.ManagementTableGroup, sonic.NetworkTableGroup, host.SystemTableGroup, host.ServicesTableGroup}
	if got := names(watchdog); !slices.Equal(got, want) {
		t.Errorf("groups of the watchdog: %v, want %v", got, want)
	}
	if got := names(switchlet); !slices.Equal(got, want) {
		t.Errorf("groups of the switchlet: %v, want %v", got, want)
	}
}
