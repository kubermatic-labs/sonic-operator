//go:build integration

// SPDX-License-Identifier: Apache-2.0
package sonic

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/artifactstate"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/host"
	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
)

// The production assembly calls this interface. Only native IO and privileged
// creation of already-existing fixture journals are substituted; host-journal
// configuration is the real SonicBackend method and starts empty.
type watchdogAssemblyFixture struct {
	*SonicBackend
	native *host.Native
}

func (f watchdogAssemblyFixture) NewHostNative() *host.Native { return f.native }
func (f watchdogAssemblyFixture) attach(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if err = vlanAuthoritySecure(info, true); err != nil {
		return err
	}
	lock, err := os.Lstat(filepath.Join(path, ".lock"))
	if err != nil {
		return err
	}
	return vlanAuthoritySecure(lock, false)
}
func (f watchdogAssemblyFixture) ConfigureNetworkJournal(path string) error {
	if err := f.attach(path); err != nil {
		return err
	}
	f.networkJournalDir = path
	return nil
}
func (f watchdogAssemblyFixture) ConfigureVLANAuthorityJournal(path string) error {
	if err := f.attach(path); err != nil {
		return err
	}
	f.journalDir = path
	return nil
}
func (f watchdogAssemblyFixture) ConfigureBreakoutJournal(path string) error {
	if err := f.attach(path); err != nil {
		return err
	}
	f.breakoutJournalDir = path
	return nil
}

func TestStandaloneWatchdogAssemblyRecoversConfiguredLegacyDependency(t *testing.T) {
	for _, dependency := range []string{"network", "vlan"} {
		t.Run(dependency, func(t *testing.T) {
			f, rdb, req := hostNetworkFixture(t)
			if dependency == "vlan" {
				dir := filepath.Join(f.dir, "vlan")
				_ = os.Mkdir(dir, 0700)
				_ = os.WriteFile(filepath.Join(dir, ".lock"), nil, 0600)
				f.backend.journalDir = dir
				f.backend.verifyVLANRuntime = func(context.Context, uint32, vlanChangeDB) error { return nil }
			}
			save := f.backend.saveConfig
			f.backend.saveConfig = func(context.Context) *swtypes.Status { return &swtypes.Status{Code: 500} }
			if dependency == "network" {
				if _, st := f.backend.EnsureNetworkResource(t.Context(), req); st == nil {
					t.Fatal("missing network pending state")
				}
			} else {
				snapshot, st := f.backend.GetVLANAuthority(t.Context(), 100)
				if st != nil {
					t.Fatal(st.Message)
				}
				if _, st = f.backend.ReconcileVLANAuthority(t.Context(), &swtypes.VLANAuthorityRequest{OwnerID: "vlan-owner", VLAN: &swtypes.VLAN{ID: 100}, AdoptionDigest: snapshot.Digest}); st == nil {
					t.Fatal("missing VLAN pending state")
				}
			}
			f.backend.saveConfig = save
			k := f.kernel()
			delete(k.Routes, hostRoute("10.0.0.0/24", ""))
			f.putKernel(k)
			seedLegacyHostPending(t, f)
			// The artifact reservation must permit this exact recorded dependency
			// without granting a new VLAN/network/host publication.
			f.backend.artifactStateDir = filepath.Join(f.dir, "artifacts")
			if err := os.Mkdir(f.backend.artifactStateDir, 0700); err != nil {
				t.Fatal(err)
			}
			if err := artifactstate.Store(f.backend.artifactStateDir, artifactstate.Reservation{Version: 1, Owner: "artifact", Token: strings.Repeat("a", 32), Manifest: strings.Repeat("b", 64), Phase: "ForeignRecovery"}); err != nil {
				t.Fatal(err)
			}
			cfg := host.RecoveryConfig{JournalDir: filepath.Join(f.dir, "journal"), RedisAddress: rdb.Options().Addr, VLANJournalDir: f.backend.journalDir, NetworkJournalDir: f.backend.networkJournalDir}
			f.backend.hostJournalDir = ""
			f.backend.networkJournalDir = ""
			f.backend.journalDir = ""
			f.backend.breakoutJournalDir = ""
			engine, err := host.NewRecoveryEngine(cfg, watchdogAssemblyFixture{SonicBackend: f.backend, native: f.native})
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			if err = engine.RecoverExpired(ctx); err != nil {
				t.Fatal("standalone assembly skipped configured dependency recovery", err)
			}
			if f.backend.hostJournalDir != cfg.JournalDir || f.backend.networkJournalDir != cfg.NetworkJournalDir || f.backend.journalDir != cfg.VLANJournalDir {
				t.Fatal("assembly did not bind exactly the supplied RecoveryConfig")
			}
			if err = host.CheckPending(cfg.JournalDir); err != nil {
				t.Fatal(err)
			}
			if !f.kernel().Routes[hostRoute("10.0.0.0/24", "")] {
				t.Fatal("standalone watchdog did not restore management runtime")
			}
		})
	}
}
