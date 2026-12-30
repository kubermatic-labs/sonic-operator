// SPDX-License-Identifier: Apache-2.0
package host

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn/txntest"
)

// ntpSwitch is a chrony fixture that models what systemd and chronyd do with
// a failing restart, and can fail every backend operation after some.
type ntpSwitch struct {
	*chronyFixture
	alive  bool
	loaded map[string]string
	// left is how many operations still succeed; negative: all.
	left   int
	failed bool
	// refuse makes every restart fail and leaves the daemon stopped; dies
	// makes a restart succeed without a daemon.
	refuse, dies bool
	dir          string
	// savedBefore is the saved configuration of the last snapshot.
	savedBefore string
}

var errBackend = errors.New("backend down")

// op runs an operation, or fails it. The first one that fails takes effect.
func (s *ntpSwitch) op(do func() error) error {
	if s.left < 0 {
		return do()
	}
	if s.left == 0 {
		if !s.failed {
			s.failed = true
			_ = do()
		}
		return errBackend
	}
	s.left--
	return do()
}

func (s *ntpSwitch) load() {
	s.loaded = map[string]string{}
	for path := range ntpFiles {
		if b, ok := s.files[path]; ok {
			s.loaded[path] = string(b)
		}
	}
}

func newNTPSwitch(t *testing.T) *ntpSwitch {
	s := &ntpSwitch{chronyFixture: newChronyFixture(t), alive: true, left: -1, dir: t.TempDir()}
	_ = os.Chmod(s.dir, 0o700)
	s.load()
	// An owner changes its settings; a first claim would be refused.
	ownSystem(t, s.open(t), ntpSuiteRequest())
	return s
}

// open returns a new engine on the switch, as a restarted switchlet or the
// watchdog has it.
func (s *ntpSwitch) open(t *testing.T) *Engine {
	t.Helper()
	n := *s.n
	n.stateDir = ""
	n.WithTransactionLocks = func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) }
	n.CAS = func(_ context.Context, _, after Database) error {
		return s.op(func() error { s.db = cloneDB(after); return nil })
	}
	n.Save = func(context.Context) error {
		return s.op(func() error { s.files["/etc/sonic/config_db.json"], _ = json.Marshal(s.db); return nil })
	}
	n.Persist = n.Save
	write, remove := s.n.WriteFile, s.n.RemoveFile
	n.WriteFile = func(path string, data []byte, mode os.FileMode) error {
		return s.op(func() error { return write(path, data, mode) })
	}
	n.RemoveFile = func(path string) error { return s.op(func() error { return remove(path) }) }
	n.Run = func(ctx context.Context, args []string, input []byte) (out []byte, err error) {
		joined := strings.Join(args, " ")
		if args[0] == "python3" {
			if !s.alive {
				return []byte("{}"), nil
			}
			return s.run(ctx, args, input)
		}
		if joined == "systemctl restart chrony.service" {
			s.alive = false
			if s.refuse {
				return nil, ErrNative
			}
			if s.left == 0 {
				s.failed = true
				return nil, ErrNative
			}
			err = s.op(func() error {
				_, err := s.run(ctx, args, input)
				s.alive = !s.dies
				s.load()
				return err
			})
			return nil, err
		}
		err = s.op(func() error {
			if joined == "systemctl show --property=ActiveState --value chrony.service" {
				out = []byte("failed\n")
				if s.alive {
					out = []byte("active\n")
				}
				return nil
			}
			out, err = s.run(ctx, args, input)
			return err
		})
		return out, err
	}
	e, err := NewEngine(s.dir, &n)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func (s *ntpSwitch) group(t *testing.T) *hostGroup {
	t.Helper()
	e := s.open(t)
	return &hostGroup{e: e, n: e.backend.(*Native)}
}

func (s *ntpSwitch) marked(t *testing.T) bool {
	t.Helper()
	_, err := os.Stat(filepath.Join(s.dir, "native-runtime", ntpRestartOwed))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return err == nil
}

// running is the whole switch: the rows, the native files, whether the
// daemon runs, and what it loaded.
func (s *ntpSwitch) running(t *testing.T) string {
	t.Helper()
	files := map[string]string{}
	for path := range ntpFiles {
		if b, ok := s.files[path]; ok {
			files[path] = string(b)
		}
	}
	loaded := maps.Clone(s.loaded)
	if !s.alive {
		loaded = nil
	}
	b, err := json.MarshalIndent(map[string]any{"db": s.db, "files": files, "alive": s.alive, "loaded": loaded}, "", " ")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// suiteGroup is the system group with the part of the network group a plan
// always has: its restore runs after the system group's and saves the restored
// configuration when the saved one changed.
type suiteGroup struct {
	txn.Group
	s *ntpSwitch
}

// Deadline is the default one, which the suite's clock waits for.
func (g suiteGroup) Deadline() time.Duration { return 0 }

func (g suiteGroup) Snapshot(ctx context.Context) ([]byte, error) {
	g.s.savedBefore = string(g.s.files["/etc/sonic/config_db.json"])
	return g.Group.Snapshot(ctx)
}

func (g suiteGroup) Restore(ctx context.Context, snapshot []byte) error {
	err := g.Group.Restore(ctx, snapshot)
	if (err == nil || errors.Is(err, txn.ErrRestartOwed)) && string(g.s.files["/etc/sonic/config_db.json"]) != g.s.savedBefore {
		err = errors.Join(err, g.Group.(*hostGroup).n.Save(ctx))
	}
	return err
}

func ntpSuiteRequest() Request {
	q := ntpRequest("1", &NTPMakeStep{ThresholdSeconds: 1, Limit: 3})
	q.System.NTP.Servers = []string{"10.0.0.2"}
	return q
}

// The system table group passes the shared crash suite with an NTP change:
// after every interruption the rows, the files and the running daemon are
// back.
func TestSystemTransactionGroupSuite(t *testing.T) {
	txntest.TestGroup(t, func(t *testing.T) *txntest.Switch {
		s := newNTPSwitch(t)
		var e *Engine
		return &txntest.Switch{
			Open: func(t *testing.T) txn.Group {
				g := s.group(t)
				e = g.e
				return suiteGroup{g, s}
			},
			Steps: []func(context.Context) error{func(ctx context.Context) error {
				out, err := e.EnsureWithin(ctx, ntpSuiteRequest())
				if err == nil && (!out.ConfigurationVerified || !out.RuntimeVerified) {
					err = errors.New("not verified")
				}
				return err
			}},
			Running: s.running,
			Saved:   func(*testing.T) string { return string(s.files["/etc/sonic/config_db.json"]) },
			Foreign: func(*testing.T) {
				s.db["MGMT_INTERFACE"] = map[string]map[string]string{"eth0|192.0.2.9/24": {"gwaddr": "192.0.2.1"}}
			},
			Reboot: func(t *testing.T) {
				s.db = Database{}
				if err := json.Unmarshal(s.files["/etc/sonic/config_db.json"], &s.db); err != nil {
					t.Fatal(err)
				}
				s.alive = true
				s.load()
			},
			FailAfter: func(_ *testing.T, n int) func() bool {
				s.left, s.failed = n, false
				return func() bool { s.left = -1; return s.failed }
			},
		}
	})
}

// appliedNTP returns a switch whose NTP change is applied, and the snapshot from
// before it.
func appliedNTP(t *testing.T) (s *ntpSwitch, snapshot []byte, before string) {
	t.Helper()
	s = newNTPSwitch(t)
	before = s.running(t)
	g := s.group(t)
	snapshot, err := g.Snapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.e.EnsureWithin(txn.Within(t.Context()), ntpSuiteRequest()); err != nil {
		t.Fatal(err)
	}
	return s, snapshot, before
}

// A restore whose NTP restart fails, or ends without a running daemon, is
// not reported as done however often it is repeated, also by the watchdog or
// after a restart. It keeps the settings restored and finishes once the
// daemon starts.
func TestNTPRestoreOwesTheRestart(t *testing.T) {
	for _, dies := range []bool{false, true} {
		s, snapshot, before := appliedNTP(t)
		s.refuse, s.dies = !dies, dies
		for attempt := range 3 {
			err := s.group(t).Restore(t.Context(), snapshot)
			if !errors.Is(err, txn.ErrRestartOwed) || !strings.Contains(err.Error(), "restart chrony.service after the NTP restore: the service is failed") {
				t.Fatalf("attempt %d with a stopped daemon: %v", attempt, err)
			}
			if !s.marked(t) {
				t.Fatal("the owed restart is not recorded")
			}
			if s.db["NTP_SERVER"]["10.0.0.1"] == nil || s.files[chronyStepFile] != nil {
				t.Fatal("the settings are not restored")
			}
		}
		s.refuse, s.dies = false, false
		if err := s.group(t).Restore(t.Context(), snapshot); err != nil {
			t.Fatal(err)
		}
		if got := s.running(t); got != before || s.marked(t) {
			t.Fatalf("not restored (marked %v):\n%s\nwant\n%s", s.marked(t), got, before)
		}
		// Done is done: another restore restarts nothing.
		restarts := s.restarts
		if err := s.group(t).Restore(t.Context(), snapshot); err != nil || s.restarts != restarts {
			t.Fatalf("a finished restore restarted again: %v", err)
		}
	}
}

// A restore whose NTP restart systemd refuses for its start limit still owes
// the restart, and names the limit and the manual step.
func TestNTPRestoreReportsTheStartLimit(t *testing.T) {
	s, snapshot, before := appliedNTP(t)
	u := &limitedUnit{service: "chrony.service", interval: "20min", stop: func() { s.alive = false }}
	g := s.group(t)
	g.n.Run = u.wrap(g.n.Run)
	err := g.Restore(t.Context(), snapshot)
	if !errors.Is(err, txn.ErrRestartOwed) || !errors.Is(err, ErrStartLimit) || !s.marked(t) {
		t.Fatalf("marked %v: %v", s.marked(t), err)
	}
	checkStartLimitText(t, err.Error(), "chrony.service")
	u.left = 1
	if err := g.Restore(t.Context(), snapshot); err != nil {
		t.Fatal(err)
	}
	if got := s.running(t); got != before || s.marked(t) {
		t.Fatalf("not restored (marked %v):\n%s\nwant\n%s", s.marked(t), got, before)
	}
}

// A crash after any step of the restore leaves a state the next restore
// finishes, and a marker left behind costs one restart only.
func TestNTPRestoreMarkerSurvivesACrash(t *testing.T) {
	t.Run("before the rows", func(t *testing.T) {
		s, snapshot, before := appliedNTP(t)
		s.left = 0
		if err := s.group(t).Restore(t.Context(), snapshot); err == nil || !s.marked(t) {
			t.Fatalf("the marker is not written before the first write: %v", err)
		}
		s.left = -1
		if err := s.group(t).Restore(t.Context(), snapshot); err != nil || s.running(t) != before {
			t.Fatalf("not restored: %v", err)
		}
	})
	t.Run("left from an earlier transaction or boot", func(t *testing.T) {
		s := newNTPSwitch(t)
		before, g := s.running(t), s.group(t)
		snapshot, err := g.Snapshot(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if err := g.n.writeRuntime(ntpRestartOwed, struct{}{}); err != nil {
			t.Fatal(err)
		}
		if err := s.group(t).Restore(t.Context(), snapshot); err != nil {
			t.Fatal(err)
		}
		if s.running(t) != before || s.restarts != 1 || s.marked(t) {
			t.Fatalf("%d restarts, marked %v", s.restarts, s.marked(t))
		}
	})
}

// Settings that disable NTP are restored also when the daemon does not run.
func TestNTPRestoreOfDisabledNTP(t *testing.T) {
	s := newNTPSwitch(t)
	s.db["NTP"]["global"]["admin_state"] = "disabled"
	snapshot, err := s.group(t).Snapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	s.db["NTP"]["global"]["admin_state"] = "enabled"
	s.refuse = true
	if err := s.group(t).Restore(t.Context(), snapshot); err != nil || s.marked(t) {
		t.Fatal(err)
	}
}

func TestRestoredNTPService(t *testing.T) {
	conf := []byte("conf")
	for _, tc := range []struct{ profile, chrony, ntpsec, want string }{
		{`{"ntpBackend":"chrony"}`, "x", "", "chrony.service"},
		{`{"ntpBackend":"ntpsec"}`, "x", "x", "ntpsec.service"},
		{"", "", "x", "ntpsec.service"},
		{"", "x", "x", "chrony.service"},
	} {
		g := &hostGroup{n: &Native{ReadFile: func(string) ([]byte, error) {
			if tc.profile == "" {
				return nil, os.ErrNotExist
			}
			return []byte(tc.profile), nil
		}}}
		snap := &hostTxnSnapshot{Files: map[string]*[]byte{}}
		if tc.chrony != "" {
			snap.Files["/etc/chrony/chrony.conf"] = &conf
		}
		if tc.ntpsec != "" {
			snap.Files["/etc/ntpsec/ntp.conf"] = &conf
		}
		if got := g.restoredNTPService(snap); got != tc.want {
			t.Errorf("%+v: %s", tc, got)
		}
	}
}

// In a watchdog pass a hanging restart leaves time for the other groups.
func TestNTPRestartTimeout(t *testing.T) {
	if got := ntpRestartTimeout(t.Context()); got != time.Minute {
		t.Error(got)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	defer cancel()
	if got := ntpRestartTimeout(ctx); got > 20*time.Second || got < 15*time.Second {
		t.Error(got)
	}
}
