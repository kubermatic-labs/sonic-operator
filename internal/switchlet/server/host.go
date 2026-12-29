// SPDX-License-Identifier: Apache-2.0
package server

import (
	"context"
	"errors"
	"flag"
	"os"
	"sync"
	"time"

	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/host"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/sonic"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn"
)

var allowHostConfig = flag.Bool("allow-host-config", false, "Deprecated: use the write ceiling group host. Allow typed host management/system configuration when read-only is disabled")
var hostJournalDir = flag.String("host-journal-dir", "", "Persistent private host recovery directory; keep configured after first use")

type hostConnectionKey struct{}

// WithConnection records in ctx the identity of the connection that carries a
// request. The transaction engine also confirms a generation that is delivered
// again over another connection. The switchlet does not use that: its status
// write confirms.
func WithConnection(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, hostConnectionKey{}, id)
}

// Connection returns the identity WithConnection recorded, or "".
func Connection(ctx context.Context) string {
	s, _ := ctx.Value(hostConnectionKey{}).(string)
	return s
}

// HostEngines opens the engine of the host journal, on first use in the fleet
// layout.
type HostEngines struct {
	engine     *host.Engine
	engineMu   sync.Mutex
	loadEngine func(context.Context) (*host.Engine, error)
}

// Engine returns the host engine, or host.ErrStorage without one.
func (s *HostEngines) Engine(ctx context.Context) (*host.Engine, error) {
	for !s.engineMu.TryLock() {
		if err := txn.Backoff(ctx, 5*time.Millisecond); err != nil {
			return nil, err
		}
	}
	defer s.engineMu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.engine == nil && s.loadEngine != nil {
		e, err := s.loadEngine(ctx)
		if err != nil {
			return nil, err
		}
		s.engine = e
	}
	if s.engine == nil {
		return nil, host.ErrStorage
	}
	return s.engine, nil
}

// watchdogTransactionJournalDir is the transaction journal the installed
// rollback watchdog must watch: the switchlet's own, when it applies through the
// transaction engine.
func watchdogTransactionJournalDir() string {
	if !*switchConfigTransactions {
		return ""
	}
	return *transactionJournalDir
}

// fleetRecoveryConfigOfSwitchlet is the recovery configuration the switchlet's own
// journals require on a switch with the fleet host bootstrap, given the
// installed one. A switchlet with --switchconfig-transactions requires the
// watchdog to pass over exactly its transaction journal. A switchlet without
// them writes no transaction journal, so it also runs beside the FleetHostV2
// watchdog, which then passes over an unused journal (and rolls back an
// entry an earlier switchlet with transactions left behind).
func fleetRecoveryConfigOfSwitchlet(installed host.RecoveryConfig) host.RecoveryConfig {
	want := host.RecoveryConfig{JournalDir: *hostJournalDir, RedisAddress: *redisAddr, VLANJournalDir: *vlanAuthorityJournalDir, BreakoutJournalDir: *breakoutJournalDir, NetworkJournalDir: *networkJournalDir, TransactionJournalDir: watchdogTransactionJournalDir()}
	if !*switchConfigTransactions {
		want.TransactionJournalDir = installed.TransactionJournalDir
	}
	return want
}

// openHostEngines opens the host journal and recovers it; writes is whether
// the local write ceiling permits host configuration.
func openHostEngines(backend *sonic.SonicBackend, writes bool) (*HostEngines, error) {
	server := &HostEngines{}
	if _, err := os.Lstat(host.RecoveryBootstrapDir); err == nil {
		if *hostJournalDir != host.FleetRecoveryConfig().JournalDir {
			return nil, host.ErrStorage
		}
		// Retain the host publication fence even when the suite needs repair. The
		// independent Bootstrap RPC must remain reachable across process restart.
		if err := backend.ConfigureHostJournal(*hostJournalDir); err != nil {
			return nil, err
		}
		server.loadEngine = func(ctx context.Context) (*host.Engine, error) {
			cfg, err := host.ReadRecoveryConfig()
			if err != nil {
				return nil, host.ErrStorage
			}
			if _, fleet := host.FleetLayout(cfg); !fleet || cfg != fleetRecoveryConfigOfSwitchlet(cfg) {
				return nil, host.ErrStorage
			}
			if _, err := (&host.Native{}).InstallationReceipt(true); err != nil {
				return nil, err
			}
			e, err := host.NewRecoveryEngine(cfg, backend)
			if err != nil {
				return nil, err
			}
			ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
			defer cancel()
			if err = e.RecoverExpired(ctx); err != nil {
				return nil, err
			}
			return e, nil
		}
		// Failed installation readiness disables Host operations, while the same
		// listener can repair its immutable suite. Lazy binding retries after repair.
		_, _ = server.Engine(context.Background())
		return server, nil
	}
	var cfg *host.RecoveryConfig
	_, configErr := os.Lstat(host.RecoveryConfigFile)
	if configErr != nil && !errors.Is(configErr, os.ErrNotExist) {
		return nil, host.ErrStorage
	}
	if writes || configErr == nil {
		installed, err := host.ReadRecoveryConfig()
		if err != nil || installed != (host.RecoveryConfig{JournalDir: *hostJournalDir, RedisAddress: *redisAddr, VLANJournalDir: *vlanAuthorityJournalDir, BreakoutJournalDir: *breakoutJournalDir, NetworkJournalDir: *networkJournalDir, TransactionJournalDir: watchdogTransactionJournalDir()}) {
			return nil, host.ErrStorage
		}
		cfg = &installed
	}
	if *hostJournalDir != "" {
		var e *host.Engine
		var err error
		if cfg != nil {
			e, err = host.NewRecoveryEngine(*cfg, backend)
		} else {
			if err := backend.ConfigureHostJournal(*hostJournalDir); err != nil {
				return nil, err
			}
			e, err = host.NewEngine(*hostJournalDir, backend.NewHostNative())
		}
		if err != nil {
			return nil, err
		}
		server.engine = e
		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cancel()
		if err = e.RecoverExpired(ctx); err != nil {
			return nil, err
		}
	} else if writes {
		return nil, host.ErrStorage
	}
	return server, nil
}
