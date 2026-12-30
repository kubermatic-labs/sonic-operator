// SPDX-License-Identifier: Apache-2.0
// The host recovery binary is independently installed from the switchlet. Its local
// systemd timer remains operational when the switchlet or cluster connection stops.
// Every run recovers expired management transactions and, when the recovery
// configuration names a transaction journal, is one pass of the independent
// rollback watchdog of the switchlet's transaction engine.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/host"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/releaseinfo"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/sonic"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn/rehearsal"
	"github.com/kubermatic-labs/sonic-operator/internal/version"
)

func main() {
	if releaseinfo.PrintRequested() || version.PrintRequested("sonic-operator-host-recovery") {
		return
	}
	boot := flag.Bool("apply-boot-mac", false, "Apply only the typed persisted management MAC at local interface startup")
	check := flag.Bool("check-installation", false, "Read-only local immutable installation qualification")
	imported := flag.String("apply-imported-boot-mac", "", "Apply a qualified fixed imported boot adapter")
	rehearse := flag.String("rehearse", "", "Read the switch's configuration and journals like a pass, but roll back only the scratch journal in this directory, which the artifact supervisor prepared before it installs this version. Changes nothing on the switch and writes no heartbeat")
	flag.Parse()
	modes := 0
	for _, on := range []bool{*boot, *check, *imported != "", *rehearse != ""} {
		if on {
			modes++
		}
	}
	if flag.NArg() != 0 || modes > 1 {
		log.Fatal("invalid local recovery mode")
	}
	if os.Geteuid() != 0 {
		log.Fatal("host recovery requires root")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	if *boot {
		if (&host.Native{Programs: host.StartPrograms}).ApplyBootMAC(ctx) != nil {
			log.Fatal("management boot MAC could not be verified")
		}
		return
	}
	cfg, err := host.ReadRecoveryConfig()
	if err != nil {
		log.Fatal("host recovery configuration unavailable")
	}
	if *check {
		if _, err := (&host.Native{}).InstallationReceipt(false); err != nil {
			log.Fatal("host installation storage unavailable")
		}
	}
	m, err := sonic.NewSonicRedisBackend(cfg.RedisAddress)
	if err != nil {
		log.Fatal("host recovery backend unavailable")
	}
	n, err := host.NewRecoveryNative(cfg, m)
	if err != nil {
		log.Fatal("host recovery journal unavailable")
	}
	// The recovery runs on the host, where its programs are: it starts
	// them as before instead of the switchlet's D-Bus, netlink and Docker API.
	n.Programs = host.StartPrograms
	if *check {
		if _, ok := host.FleetLayout(cfg); !ok {
			log.Fatal("unqualified recovery layout")
		}
		p, err := n.QualifyInstalledProfile(ctx)
		if err != nil || n.VerifyRecoveryUnits(ctx) != nil || n.QualifyImportedAdoption(ctx, p) != nil {
			log.Fatal("host installation qualification failed")
		}
		r, err := n.InstallationReceipt(false)
		if err != nil {
			log.Fatal("host installation identity unavailable")
		}
		_ = json.NewEncoder(os.Stdout).Encode(host.PublicInstallationCheck(r))
		return
	}
	if *imported != "" {
		if n.ApplyImportedBootMAC(ctx, *imported) != nil {
			log.Fatal("imported boot MAC could not be verified")
		}
		return
	}
	e, err := host.NewEngine(cfg.JournalDir, n)
	if err != nil {
		log.Fatal("host recovery journal unavailable")
	}
	if *rehearse != "" {
		if err := rehearsePass(ctx, *rehearse, cfg, m, e); err != nil {
			log.Fatalf("rehearsal of the rollback watchdog failed: %v", err)
		}
		return
	}
	failed := false
	if e.RecoverExpired(ctx) != nil {
		log.Print("host management recovery remains pending")
		failed = true
	}
	if cfg.TransactionJournalDir != "" {
		if err := watchTransactions(ctx, cfg.TransactionJournalDir, m, e); err != nil {
			// No heartbeat is written: the switchlet refuses SwitchConfig
			// transactions until a pass succeeds.
			log.Printf("transaction rollback watchdog over %s (transactionJournalDir of %s) failed; the switchlet refuses SwitchConfig transactions until a pass succeeds: %v", cfg.TransactionJournalDir, host.RecoveryConfigFile, err)
			failed = true
		}
	}
	if failed {
		os.Exit(1)
	}
}

// watchTransactions is one pass of the independent rollback watchdog: it
// restores the snapshot of a generation that passed its deadline without
// confirmation, with the same journal code and table group drivers as the
// switchlet (transactionGroups), and then refreshes the heartbeat the switchlet requires before it
// applies.
func watchTransactions(ctx context.Context, dir string, m *sonic.SonicBackend, h *host.Engine) error {
	groups, err := transactionGroups(dir, m, h)
	if err != nil {
		return err
	}
	engine, err := txn.Open(dir, groups, txn.Options{})
	if err != nil {
		return err
	}
	_, err = engine.Watch(ctx)
	return err
}

// groupBackend is the part of the CONFIG_DB backend that restores.
type groupBackend interface {
	TransactionGroups(dir string) ([]txn.Group, error)
}

// rehearsePass does what a pass does before it writes: it opens the management
// and the transaction journal of this switch with the real table groups. It then
// rolls back the generation of the scratch journal in dir.
func rehearsePass(ctx context.Context, dir string, cfg host.RecoveryConfig, m groupBackend, h *host.Engine) error {
	if cfg.TransactionJournalDir == "" {
		return fmt.Errorf("%s names no transactionJournalDir", host.RecoveryConfigFile)
	}
	// A pending change is no error: the installed watchdog takes care of it.
	if err := host.CheckPending(cfg.JournalDir); err != nil && !errors.Is(err, host.ErrConflict) {
		return fmt.Errorf("management journal: %w", err)
	}
	groups, err := transactionGroups(cfg.TransactionJournalDir, m, h)
	if err != nil {
		return err
	}
	if _, err := txn.Open(cfg.TransactionJournalDir, groups, txn.Options{}); err != nil {
		return err
	}
	return rehearsal.Run(ctx, dir, groups)
}

// transactionGroups returns the drivers of every table group a generation can
// write: the CONFIG_DB groups of m, and the management and system groups of the
// host engine h. They are the groups of the switchlet
// (server.TransactionGroups).
func transactionGroups(dir string, m groupBackend, h *host.Engine) ([]txn.Group, error) {
	groups, err := m.TransactionGroups(dir)
	if err != nil {
		return nil, err
	}
	hostGroups, err := h.TransactionGroups()
	if err != nil {
		return nil, err
	}
	return append(groups, hostGroups...), nil
}
