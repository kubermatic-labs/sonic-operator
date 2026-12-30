// SPDX-License-Identifier: Apache-2.0

package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/ceiling"
	swerrors "github.com/kubermatic-labs/sonic-operator/internal/switchlet/errors"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/host"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn"
	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
)

// hostReleaseServer is a server with a host engine whose host record holds a
// claim of the system settings and one of the management interface, as an
// earlier generation left them.
type hostReleaseServer struct {
	*proxyServer
	backend            *ownBackend
	clock              *txClock
	db                 host.Database
	record             string
	ownership          string
	system, management string
	unreadable         bool
	// onResolve runs once, before the host engine is used next.
	onResolve func()
}

func newHostReleaseServer(t *testing.T) *hostReleaseServer {
	t.Helper()
	b := &ownBackend{txBackend: &txBackend{applied: map[string]bool{}, saved: map[string]bool{}}, blocked: map[string]bool{}}
	s := &hostReleaseServer{backend: b, clock: &txClock{sec: 10},
		system:     swtypes.SwitchletOwnerID("System", "switch"),
		management: swtypes.SwitchletOwnerID("Management", "switch"),
		db: host.Database{
			"NTP_SERVER":     {"192.0.2.7": {"NULL": "NULL"}},
			"MGMT_INTERFACE": {"eth0|192.0.2.10/24": {"gwaddr": "192.0.2.1"}},
		}}
	dirs := map[string]string{}
	for _, name := range []string{"host", "txn", "own"} {
		dirs[name] = filepath.Join(t.TempDir(), name)
		if err := os.Mkdir(dirs[name], 0o700); err != nil {
			t.Fatal(err)
		}
	}
	n := &host.Native{
		Load: func(context.Context) (host.Database, error) {
			if s.unreadable {
				return nil, errors.New("injected")
			}
			return s.db, nil
		},
		CAS: func(context.Context, host.Database, host.Database) error {
			t.Error("a release wrote CONFIG_DB")
			return nil
		},
		Persist:              func(context.Context) error { return nil },
		WithTransactionLocks: func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) },
		Run: func(_ context.Context, args []string, _ []byte) ([]byte, error) {
			if strings.Join(args, " ") == "ip -j address show dev eth0" {
				return []byte(`[{"address":"02:00:00:00:00:01"}]`), nil
			}
			t.Errorf("a release ran %v", args)
			return nil, errors.New("unexpected")
		},
		ReadFile: func(path string) ([]byte, error) {
			if path == "/etc/sonic/config_db.json" {
				return json.Marshal(s.db)
			}
			return nil, os.ErrNotExist
		},
		WriteFile:  func(path string, _ []byte, _ os.FileMode) error { t.Errorf("a release wrote %s", path); return nil },
		RemoveFile: func(path string) error { t.Errorf("a release removed %s", path); return nil },
	}
	engine, err := host.NewEngine(dirs["host"], n)
	if err != nil {
		t.Fatal(err)
	}
	resolve := func(ctx context.Context) (*host.Engine, error) {
		if f := s.onResolve; f != nil {
			s.onResolve = nil
			f()
		}
		return engine, ctx.Err()
	}
	s.proxyServer = &proxyServer{SwitchBackend: b}
	s.hostEngine.Store(&resolve)
	s.transactions, err = txn.Open(dirs["txn"], append([]txn.Group{txGroup{b.txBackend}}, hostTransactionGroups(s.resolveHostEngine)...), txn.Options{Clock: s.clock, Logf: t.Logf, ConfirmSettle: -1})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.transactions.Recover(t.Context()); err != nil {
		t.Fatal(err)
	}
	b.guard = s.transactions.Guard
	s.writes, _ = ceiling.Parse("network,host")
	s.ownership = filepath.Join(dirs["own"], "ownership.json")
	if err := configureOwnership(t.Context(), s.proxyServer, s.ownership, true); err != nil {
		t.Fatal(err)
	}
	s.record = filepath.Join(dirs["host"], "host.json")
	s.claim(t, s.system, s.management)
	// The generation that set both.
	if err := s.proxyServer.ownership.save(&ownershipRecord{Version: ownershipRecordVersion, SwitchConfigUID: "uid", Generation: 1, Claims: s.claims()}); err != nil {
		t.Fatal(err)
	}
	return s
}

func (s *hostReleaseServer) passDeadline() {
	s.clock.mu.Lock()
	defer s.clock.mu.Unlock()
	s.clock.sec += host.SystemDeadline.Seconds()
}

func (s *hostReleaseServer) claims() []string {
	return []string{"Management/" + s.management, "System/" + s.system}
}

func (s *hostReleaseServer) claim(t *testing.T, system, management string) {
	t.Helper()
	b := `{"management":{"owner":"` + management + `","target":"switch","revision":"1"},"system":{"owner":"` + system + `","target":"switch","revision":"1"}}`
	if err := os.WriteFile(s.record, []byte(b), 0o600); err != nil {
		t.Fatal(err)
	}
}

// claimed returns the kinds that host.json holds a claim of.
func (s *hostReleaseServer) claimed(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(s.record)
	if err != nil {
		t.Fatal(err)
	}
	var r map[string]json.RawMessage
	if err := json.Unmarshal(b, &r); err != nil {
		t.Fatal(err)
	}
	var out []string
	for kind := range r {
		out = append(out, kind)
	}
	slices.Sort(out)
	return strings.Join(out, ",")
}

// A confirmed generation without the system settings or the management
// interface gives up the switch's claim of them, so that the next object is a
// first claim. The settings stay, and what the generation still claims stays
// claimed.
func TestDroppedHostSettingsReleaseTheirClaim(t *testing.T) {
	for name, tc := range map[string]struct {
		keep func(*hostReleaseServer) []string
		want string
	}{
		"both":                 {func(*hostReleaseServer) []string { return nil }, ""},
		"system":               {func(s *hostReleaseServer) []string { return []string{"Management/" + s.management} }, "management"},
		"management":           {func(s *hostReleaseServer) []string { return []string{"System/" + s.system} }, "system"},
		"none":                 {(*hostReleaseServer).claims, "management,system"},
		"kinds are kept":       {func(*hostReleaseServer) []string { return []string{"Management/*", "System/*"} }, "management,system"},
		"claimed by a new one": {func(*hostReleaseServer) []string { return []string{"Management/other", "System/other"} }, "management,system"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newHostReleaseServer(t)
			apply(t, s.proxyServer, ownedRequest(2, append(tc.keep(s), "VRF/a"), "a"))
			if got := s.claimed(t); got != tc.want {
				t.Fatalf("host.json claims %q, want %q", got, tc.want)
			}
			if len(s.db["NTP_SERVER"]) != 1 || len(s.db["MGMT_INTERFACE"]) != 1 {
				t.Fatalf("settings lost: %v", s.db)
			}
		})
	}
}

// A generation that is not confirmed gives nothing up: its rollback restores
// host.json as it was.
func TestRolledBackGenerationKeepsHostClaims(t *testing.T) {
	s := newHostReleaseServer(t)
	before, err := os.ReadFile(s.record)
	if err != nil {
		t.Fatal(err)
	}
	r := ownedRequest(2, []string{"VRF/a"}, "a")
	if out, err := s.ApplySwitchConfig(onConnection(t.Context(), "c1"), r); err != nil || out.GetStatus().GetCode() != swerrors.CONFIRMATION_REQUIRED {
		t.Fatalf("%+v %v", out, err)
	}
	if got := s.claimed(t); got != "" {
		t.Fatalf("the release is not part of the transaction: %q", got)
	}
	s.passDeadline()
	if done, err := s.transactions.Expire(t.Context()); !done || err != nil {
		t.Fatal(done, err)
	}
	if after, err := os.ReadFile(s.record); err != nil || string(after) != string(before) {
		t.Fatalf("host.json is not restored: %s %v", after, err)
	}
	if got := recordedClaims(t, s.ownership); !slices.Equal(got, s.claims()) {
		t.Fatalf("ownership record %v", got)
	}
}

// A generation that arrives after the deadline of an unconfirmed one, before
// the timer rolled that one back, still releases the claims the rollback
// restores. If the deadline passes only after the claims were read, they stay,
// the log names them, and the next generation releases them.
func TestReleaseAfterAnExpiredGeneration(t *testing.T) {
	for name, tc := range map[string]struct {
		late bool
		want string
	}{
		"expired before the generation": {false, ""},
		"expires while it is prepared":  {true, "management,system"},
	} {
		t.Run(name, func(t *testing.T) {
			var logged bytes.Buffer
			log.SetOutput(&logged)
			defer log.SetOutput(os.Stderr)
			s := newHostReleaseServer(t)
			if out, err := s.ApplySwitchConfig(onConnection(t.Context(), "c1"), ownedRequest(2, []string{"VRF/a"}, "a")); err != nil || out.GetStatus().GetCode() != swerrors.CONFIRMATION_REQUIRED {
				t.Fatalf("%+v %v", out, err)
			}
			if tc.late {
				s.onResolve = s.passDeadline
			} else {
				s.passDeadline()
			}
			apply(t, s.proxyServer, ownedRequest(3, []string{"VRF/a"}, "a"))
			if got := s.claimed(t); got != tc.want {
				t.Fatalf("host.json claims %q, want %q", got, tc.want)
			}
			for _, claim := range s.claims() {
				if got := strings.Contains(logged.String(), "generation 3 is applied without") && strings.Contains(logged.String(), "still holds the claim "+claim+". The next generation without these settings tries to release it"); got != tc.late {
					t.Fatalf("%s logged %v, want %v:\n%s", claim, got, tc.late, logged.String())
				}
			}
			apply(t, s.proxyServer, ownedRequest(4, []string{"VRF/a"}, "a"))
			if got := s.claimed(t); got != "" {
				t.Fatalf("host.json still claims %q", got)
			}
		})
	}
}

// A claim the switch cannot release now, or must not, does not hold up the
// generation. It stays, and a later generation releases it, although the
// ownership record does not list it any more.
func TestUnreleasableHostClaimStays(t *testing.T) {
	const both = "management,system"
	for name, tc := range map[string]struct {
		hinder, repair func(*testing.T, *hostReleaseServer)
	}{
		"the host tables cannot be read": {
			func(_ *testing.T, s *hostReleaseServer) { s.unreadable = true },
			func(_ *testing.T, s *hostReleaseServer) { s.unreadable = false }},
		"outside the write ceiling": {
			func(_ *testing.T, s *hostReleaseServer) { s.writes, _ = ceiling.Parse("network") },
			func(_ *testing.T, s *hostReleaseServer) { s.writes, _ = ceiling.Parse("network,host") }},
		"a manager wrote the settings itself": {
			func(t *testing.T, s *hostReleaseServer) { s.claim(t, "uid-1", "uid-2") },
			func(t *testing.T, s *hostReleaseServer) { s.claim(t, s.system, s.management) }},
	} {
		t.Run(name, func(t *testing.T) {
			s := newHostReleaseServer(t)
			tc.hinder(t, s)
			apply(t, s.proxyServer, ownedRequest(2, []string{"VRF/a"}, "a"))
			if got := s.claimed(t); got != both {
				t.Fatalf("host.json claims %q, want %q", got, both)
			}
			tc.repair(t, s)
			apply(t, s.proxyServer, ownedRequest(3, []string{"VRF/a"}, "a"))
			if got := s.claimed(t); got != "" {
				t.Fatalf("host.json still claims %q", got)
			}
		})
	}
}

// Without a trusted ownership record nothing is given up, unless an operator
// confirmed the claims of the generation.
func TestHostClaimsWithUnknownOwnership(t *testing.T) {
	for _, confirmed := range []bool{false, true} {
		s := newHostReleaseServer(t)
		if err := os.Remove(s.ownership); err != nil {
			t.Fatal(err)
		}
		r := ownedRequest(2, []string{"VRF/a"}, "a")
		want := "management,system"
		if confirmed {
			r.Ownership.ConfirmedGeneration, want = 2, ""
		}
		apply(t, s.proxyServer, r)
		if got := s.claimed(t); got != want {
			t.Fatalf("confirmed %v: host.json claims %q, want %q", confirmed, got, want)
		}
	}
}
