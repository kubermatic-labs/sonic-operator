// SPDX-License-Identifier: Apache-2.0
package artifact

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/artifactstate"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/host"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn/rehearsal"
)

// watchdogSwitch is a provisioned switch whose timer is simulated: step is five
// seconds, in which the installed watchdog makes a pass and the supervisor a
// step. After every step it checks what must always hold.
type watchdogSwitch struct {
	*provisionedSwitch
	old, new  []byte
	pass      WatchdogPass
	rehearsed bool // the new version passed a rehearsal

	// What the new version does wrong.
	failsRehearsal, failsPass, noHeartbeat, forgetsGroup bool
	// Nothing runs passes, or the previous version fails too.
	timerDead, oldFails bool
	unitsErr            error
	onRehearse          func()
	onLastPass          func()
}

var watchdogGroups = []string{"management", "network"}

func newWatchdogSwitch(t *testing.T) *watchdogSwitch {
	t.Helper()
	p := newProvisionedSwitch(t)
	w := &watchdogSwitch{provisionedSwitch: p,
		old: append(testELF(), []byte("watchdog v1")...),
		new: append(testELF(), []byte("watchdog v2 "+rehearsal.Protocol)...)}
	for _, dir := range []string{"var/lib/sonic-operator", "etc/sonic", watchdogTxnDir} {
		if err := os.MkdirAll(filepath.Join(p.root, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	w.image("one")
	w.write(watchdogPath, w.old, 0o755)
	w.write(watchdogZTPRecord, []byte(Digest(w.old)+"  "+host.RecoveryBinaryFile+"\n"), 0o600)
	w.wire()
	w.timer()
	w.store(w.new)
	return w
}

// image names the running SONiC image.
func (w *watchdogSwitch) image(version string) {
	data := []byte("build_version: '" + version + "'\n")
	w.write("etc/sonic/sonic_version.yml", data, 0o644)
	w.e.Policy.ImageSHA256 = Digest(data)
}

// otherImage is a second SONiC image, with the watchdog that ZTP installed there.
type otherImage struct {
	root, version string
	watchdog      []byte
}

func newOtherImage(t *testing.T) *otherImage {
	t.Helper()
	b := newWatchdogSwitch(t)
	o := &otherImage{root: b.root, version: "two", watchdog: append(testELF(), []byte("watchdog of image two")...)}
	b.write(watchdogPath, o.watchdog, 0o755)
	b.write(watchdogZTPRecord, []byte(Digest(o.watchdog)+"  "+host.RecoveryBinaryFile+"\n"), 0o600)
	b.e.Close()
	if err := os.RemoveAll(filepath.Join(b.root, "host")); err != nil {
		t.Fatal(err)
	}
	return o
}

// bootImage boots o, and leaves the image that ran until now in o. The images
// have nothing but /host in common.
func (w *watchdogSwitch) bootImage(o *otherImage) {
	w.t.Helper()
	data, err := os.ReadFile(filepath.Join(w.root, "etc/sonic/sonic_version.yml"))
	if err != nil {
		w.t.Fatal(err)
	}
	version := strings.Trim(strings.TrimPrefix(string(data), "build_version: "), "'\n")
	w.e.Close()
	if err := os.Rename(filepath.Join(w.root, "host"), filepath.Join(o.root, "host")); err != nil {
		w.t.Fatal(err)
	}
	w.root, o.root = o.root, w.root
	w.old, o.watchdog = o.watchdog, w.old
	version, o.version = o.version, version
	w.image(version)
	w.powerLoss()
}

// wire connects an opened engine to the simulated switch.
func (w *watchdogSwitch) wire() {
	w.e.Watchdog = w
	w.e.Preflight = func(Bundle) error { return w.e.verifyProvisioned() }
	w.e.MutationGuard = func(_ context.Context, action func() error) error {
		if entry, err := txn.InFlight(w.e.transactionDir()); err != nil || entry != nil {
			return fmt.Errorf("%w: SwitchConfig transaction", artifactstate.ErrForeignPending)
		}
		return action()
	}
}

func (w *watchdogSwitch) CheckUnits(context.Context) error { return w.unitsErr }
func (w *watchdogSwitch) LastPass(context.Context) (WatchdogPass, error) {
	p := w.pass
	if w.onLastPass != nil {
		w.onLastPass()
	}
	return p, nil
}
func (w *watchdogSwitch) Monotonic() (int64, error) { return w.uptime.Microseconds(), nil }
func (w *watchdogSwitch) Rehearse(ctx context.Context, program, dir string) error {
	if w.onRehearse != nil {
		w.onRehearse()
	}
	if data, err := os.ReadFile(program); err != nil || !bytes.Equal(data, w.new) {
		w.t.Errorf("another program is rehearsed: %v", err)
	}
	if w.failsRehearsal {
		return errors.New("cannot open the journal")
	}
	var groups []txn.Group
	for _, name := range watchdogGroups {
		groups = append(groups, &txnGroup{name: name})
	}
	if err := rehearsal.Run(ctx, dir, groups); err != nil {
		return err
	}
	w.rehearsed = true
	return nil
}

func (w *watchdogSwitch) watchdog() []byte {
	w.t.Helper()
	data, err := os.ReadFile(filepath.Join(w.root, watchdogPath))
	if err != nil {
		w.t.Fatalf("no watchdog is installed: %v", err)
	}
	return data
}

// timer is a pass of the installed version.
func (w *watchdogSwitch) timer() {
	w.uptime += 5 * time.Second
	if w.timerDead {
		return
	}
	isNew := bytes.Equal(w.watchdog(), w.new)
	w.pass = WatchdogPass{Started: w.uptime.Microseconds(), Finished: true, Good: true}
	if isNew && w.failsPass || !isNew && w.oldFails {
		w.pass.Good = false
		return
	}
	if isNew && w.noHeartbeat {
		return
	}
	groups := watchdogGroups
	if isNew && w.forgetsGroup {
		groups = groups[:1]
	}
	data, err := json.Marshal(txn.Heartbeat{Version: 1, BootID: w.boot, Uptime: w.uptime.Seconds(), Groups: groups})
	if err != nil {
		w.t.Fatal(err)
	}
	w.write(filepath.Join(watchdogTxnDir, "watchdog.json"), data, 0o600)
}

func (w *watchdogSwitch) declared() WatchdogRelease {
	return WatchdogRelease{Owner: w.uid, Target: "leaf1", Generation: w.gen, SHA256: Digest(w.new)}
}

func (w *watchdogSwitch) stageNew() {
	w.t.Helper()
	if err := w.e.StageWatchdog(w.t.Context(), w.declared()); err != nil {
		w.t.Fatal(err)
	}
}

func (w *watchdogSwitch) state() *watchdogJournal {
	w.t.Helper()
	j, err := w.e.loadWatchdog()
	if err != nil {
		w.t.Fatal(err)
	}
	return j
}

func (w *watchdogSwitch) step() error {
	w.t.Helper()
	w.timer()
	_, err := w.e.TickWatchdog(w.t.Context())
	w.invariants()
	return err
}

// invariants are the rules of the design that hold at every moment.
func (w *watchdogSwitch) invariants() {
	w.t.Helper()
	have := w.watchdog()
	isNew := bytes.Equal(have, w.new)
	if !isNew && !bytes.Equal(have, w.old) {
		w.t.Fatal("the installed watchdog is neither the previous nor the new version")
	}
	if !isNew {
		return
	}
	if !w.rehearsed {
		w.t.Fatal("a version that passed no rehearsal is installed")
	}
	if j := w.state(); j.Phase != watchdogConfirmed && w.idle() {
		w.t.Fatalf("transactions may start while the new version is not proven (%s)", j.Phase)
	}
}

func (w *watchdogSwitch) idle() bool {
	r, err := artifactstate.Read(w.e.reservationDir())
	if err != nil {
		w.t.Fatal(err)
	}
	return r == nil || r.Phase == "Idle"
}

// finish steps until the upgrade has ended and returns its journal.
func (w *watchdogSwitch) finish() *watchdogJournal {
	w.t.Helper()
	var err error
	for range 200 {
		if err = w.step(); w.state().Released {
			break
		}
	}
	j := w.state()
	if !j.Released || !w.idle() {
		w.t.Fatalf("not ended: %+v %v", j, err)
	}
	want := w.old
	if j.Phase == watchdogConfirmed {
		want = w.new
	}
	if !bytes.Equal(w.watchdog(), want) {
		w.t.Fatalf("%s with the wrong version installed", j.Phase)
	}
	for _, p := range []string{watchdogRehearsalPath, w.e.watchdogState("new"), w.e.watchdogState("old"), w.e.watchdogState("rehearsal")} {
		if _, err := os.Lstat(filepath.Join(w.root, p)); !errors.Is(err, os.ErrNotExist) {
			w.t.Errorf("%s is left: %v", p, err)
		}
	}
	return j
}

// restartSupervisor and powerLoss shadow the ones of the switchlet tests.
func (w *watchdogSwitch) restartSupervisor() { w.reopen(); w.wire() }
func (w *watchdogSwitch) powerLoss() {
	w.reboot()
	w.pass = WatchdogPass{}
	w.wire()
}

// txnGroup is a table group that holds nothing.
type txnGroup struct{ name string }

func (g *txnGroup) Name() string                             { return g.name }
func (g *txnGroup) Deadline() time.Duration                  { return time.Minute }
func (g *txnGroup) Snapshot(context.Context) ([]byte, error) { return []byte("{}"), nil }
func (g *txnGroup) Restore(context.Context, []byte) error    { return nil }
func (g *txnGroup) Persist(context.Context) error            { return nil }

// transaction starts a SwitchConfig transaction that waits for confirmation.
func (w *watchdogSwitch) transaction() {
	w.t.Helper()
	e, err := txn.Open(w.e.transactionDir(), []txn.Group{&txnGroup{"network"}}, txn.Options{ConfirmSettle: -1, Logf: w.t.Logf})
	if err != nil {
		w.t.Fatal(err)
	}
	if err := e.Recover(w.t.Context()); err != nil {
		w.t.Fatal(err)
	}
	r, err := e.Apply(w.t.Context(), txn.Plan{Generation: txn.Generation{UID: "sc", Number: 1, Digest: strings.Repeat("a", 64)}, Groups: []string{"network"},
		Apply: func(context.Context) error { return nil }, Verify: func(context.Context) error { return nil }}, "c1")
	if err != nil || r.Outcome != txn.OutcomeAwaitingConfirmation {
		w.t.Fatalf("%+v %v", r, err)
	}
}

func (w *watchdogSwitch) noTransaction() {
	w.t.Helper()
	if err := os.Remove(filepath.Join(w.e.transactionDir(), txn.JournalFile)); err != nil {
		w.t.Fatal(err)
	}
}

func TestWatchdogUpgrade(t *testing.T) {
	w := newWatchdogSwitch(t)
	w.stageNew()
	if j := w.finish(); j.Phase != watchdogConfirmed || j.Passes != 3 || j.Kept[j.Image] != Digest(w.new) || j.Reason != "" {
		t.Fatalf("%+v", j)
	}
	// The ZTP script reads these fields.
	raw, err := os.ReadFile(filepath.Join(w.root, w.e.watchdogState("journal.json")))
	if err != nil || !strings.Contains(string(raw), `"released":true`) || !strings.Contains(string(raw), `"kept":{"`+w.e.Policy.ImageSHA256+`":"`+Digest(w.new)+`"}`) || !strings.Contains(string(raw), `"image":"`+w.e.Policy.ImageSHA256+`","imageName":"SONiC-OS-one"`) {
		t.Fatalf("%s %v", raw, err)
	}
	// Asked again it does nothing, and the next release starts from this one.
	w.stageNew()
	if !w.state().Released {
		t.Fatal("a confirmed release was staged again")
	}
	w.old, w.new = w.new, append(testELF(), []byte("watchdog v3 "+rehearsal.Protocol)...)
	w.gen, w.rehearsed = 2, false
	w.store(w.new)
	w.stageNew()
	if j := w.finish(); j.Phase != watchdogConfirmed {
		t.Fatalf("%+v", j)
	}
}

// A pass that ends while the supervisor looks at the one before does not make a
// good version fail: its heartbeat is not taken for that of the other.
func TestWatchdogPassDuringTheCheck(t *testing.T) {
	w := newWatchdogSwitch(t)
	w.stageNew()
	for w.state().Phase != watchdogProving {
		if err := w.step(); err != nil {
			t.Fatal(err)
		}
	}
	w.onLastPass = func() { w.onLastPass = nil; w.timer() }
	if err := w.step(); err != nil {
		t.Fatal(err)
	}
	// The same pass again, before the timer starts the next one.
	if _, err := w.e.TickWatchdog(t.Context()); err != nil {
		t.Fatal(err)
	}
	if j := w.finish(); j.Phase != watchdogConfirmed {
		t.Fatalf("%+v", j)
	}
}

// Every way to fail ends with the previous version, and is final for the
// generation.
func TestWatchdogUpgradeGoesBack(t *testing.T) {
	for name, tc := range map[string]struct {
		damage func(*watchdogSwitch)
		reason string
	}{
		"rehearsal":          {func(w *watchdogSwitch) { w.failsRehearsal = true }, WatchdogRehearsalFailed},
		"pass fails":         {func(w *watchdogSwitch) { w.failsPass = true }, WatchdogProofFailed},
		"no heartbeat":       {func(w *watchdogSwitch) { w.noHeartbeat = true }, WatchdogProofFailed},
		"forgets a group":    {func(w *watchdogSwitch) { w.forgetsGroup = true }, WatchdogProofFailed},
		"timer changed":      {func(w *watchdogSwitch) { w.whenProving(func() { w.unitsErr = errors.New("timer stopped") }) }, WatchdogProofFailed},
		"no pass":            {func(w *watchdogSwitch) { w.whenProving(func() { w.timerDead = true }) }, WatchdogRestoredUnproven},
		"both versions fail": {func(w *watchdogSwitch) { w.failsPass = true; w.whenProving(func() { w.oldFails = true }) }, WatchdogRestoredUnproven},
		"bad third pass": {func(w *watchdogSwitch) {
			w.e.onWrite = func(string) { w.failsPass = w.state() != nil && w.state().Passes == 2 }
		}, WatchdogProofFailed},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWatchdogSwitch(t)
			tc.damage(w)
			w.stageNew()
			j := w.finish()
			if j.Phase != watchdogRolledBack || j.Reason != tc.reason || !j.final() || len(j.Kept) != 0 {
				t.Fatalf("%+v", j)
			}
			w.stageNew()
			if !w.state().Released {
				t.Fatal("a failed version is tried again for the same generation")
			}
		})
	}
}

// whenProving calls f once the new version is installed.
func (w *watchdogSwitch) whenProving(f func()) {
	w.e.onWrite = func(string) {
		if j := w.state(); j != nil && j.Phase == watchdogProving {
			f()
		}
	}
}

// While the installed version fails too, for example because Redis is down, the
// new one is neither rehearsed nor installed, and is not condemned.
func TestWatchdogUpgradeWaitsForAWorkingWatchdog(t *testing.T) {
	for _, when := range []string{watchdogStaged, watchdogRehearsed} {
		t.Run(when, func(t *testing.T) {
			for _, recovers := range []bool{true, false} {
				w := newWatchdogSwitch(t)
				w.stageNew()
				if when == watchdogRehearsed {
					if err := w.step(); err != nil {
						t.Fatal(err)
					}
				}
				w.oldFails, w.failsPass, w.failsRehearsal = true, true, true
				for range 5 {
					if err := w.step(); err == nil || !strings.Contains(err.Error(), "installed rollback watchdog") {
						t.Fatalf("%v", err)
					}
				}
				if j := w.state(); j.Phase != when || !w.idle() {
					t.Fatalf("went on: %+v", j)
				}
				if recovers {
					w.oldFails, w.failsPass, w.failsRehearsal = false, false, false
					if j := w.finish(); j.Phase != watchdogConfirmed {
						t.Fatalf("%+v", j)
					}
					continue
				}
				if j := w.finish(); j.Phase != watchdogRolledBack || j.Reason != WatchdogNotStarted || j.final() || !strings.Contains(j.Detail, "installed rollback watchdog") {
					t.Fatalf("%+v", j)
				}
			}
		})
	}
}

// crash is what a panic in onWrite carries.
type crash struct{}

// A crash or a power loss before or after every file replacement of a good and
// of a bad upgrade ends with one version, and never leaves the switch without a
// working one (invariants). A good version must not be condemned to
// anything but "interrupted".
func TestWatchdogUpgradeSurvivesACrashAtEveryStep(t *testing.T) {
	for kind, bad := range map[string]bool{"good": false, "bad": true} {
		for how, restart := range map[string]func(*watchdogSwitch){"supervisor crash": (*watchdogSwitch).restartSupervisor, "power loss": (*watchdogSwitch).powerLoss} {
			t.Run(kind+"/"+how, func(t *testing.T) {
				t.Parallel() // Nearly all of the time is spent in fsync.
				reached := map[string]bool{}
				for at := 1; ; at++ {
					w := newWatchdogSwitch(t)
					w.failsPass = bad
					writes := 0
					w.e.onWrite = func(string) {
						if writes++; writes == at {
							panic(crash{})
						}
					}
					crashed := func() (crashed bool) {
						defer func() {
							if r := recover(); r != nil {
								if _, ok := r.(crash); !ok {
									panic(r)
								}
								crashed = true
							}
						}()
						w.stageNew()
						w.finish()
						return false
					}()
					if !crashed {
						if at < 20 {
							t.Fatalf("only %d places to crash at", at-1)
						}
						break
					}
					w.invariants()
					phase := "none"
					if j := w.state(); j != nil {
						phase = j.Phase
					}
					reached[phase] = true
					restart(w)
					w.invariants()
					if phase == "none" {
						w.timer()
						w.stageNew()
					}
					j := w.finish()
					where := fmt.Sprintf("crash %d in %s: %s %s", at, phase, j.Phase, j.Reason)
					if j.Phase == watchdogConfirmed && bad {
						t.Fatal("confirmed a bad version, " + where)
					}
					if how == "power loss" && slices.Contains([]string{watchdogInstalling, watchdogProving}, phase) && j.Phase != watchdogRolledBack {
						t.Fatal("an unproven version stayed after a power loss, " + where)
					}
					if !bad && j.Phase != watchdogConfirmed && !slices.Contains([]string{WatchdogNotStarted, WatchdogRehearsalInterrupted, WatchdogProofInterrupted}, j.Reason) {
						t.Fatal("a crash condemned a good version, " + where)
					}
				}
				want := []string{"none", watchdogStaged, watchdogRehearsing, watchdogRehearsed, watchdogInstalling, watchdogProving, watchdogConfirmed}
				if bad {
					want = append(want[:6], watchdogRollingBack, watchdogRolledBack)
				}
				for _, phase := range want {
					if !reached[phase] {
						t.Errorf("no crash in %s", phase)
					}
				}
			})
		}
	}
}

// runUntilCrash upgrades until the file replacement at, or its end.
func (w *watchdogSwitch) runUntilCrash(at int, upgrade func()) (crashed bool) {
	writes := 0
	w.e.onWrite = func(string) {
		if writes++; writes == at {
			panic(crash{})
		}
	}
	defer func() {
		if r := recover(); r != nil {
			if _, ok := r.(crash); !ok {
				panic(r)
			}
			crashed = true
		}
	}()
	upgrade()
	w.e.onWrite = nil
	return false
}

// files are the files of a SONiC image, without the shared /host.
func (w *watchdogSwitch) files(root string) map[string]string {
	w.t.Helper()
	out := map[string]string{}
	if err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			if p == filepath.Join(root, "host") {
				return filepath.SkipDir
			}
			return err
		}
		data, err := os.ReadFile(p)
		out[strings.TrimPrefix(p, root)] = Digest(data)
		return err
	}); err != nil {
		w.t.Fatal(err)
	}
	return out
}

// A power loss at every file replacement, and then another SONiC image boots. If
// the journal excludes that anything was installed, that image ends the upgrade
// as NotStarted. Otherwise it changes neither its own watchdog nor the shared
// journal, keeps transactions out while the first image has an unproven version,
// and says which image to boot. That one ends the upgrade.
func TestWatchdogUpgradeInAnotherImage(t *testing.T) {
	reached := map[string]bool{}
	for at := 1; at < 100; at++ {
		w, other := newWatchdogSwitch(t), newOtherImage(t)
		// Half of them go back in the first image.
		w.failsPass = at%2 == 0
		if !w.runUntilCrash(at, func() { w.stageNew(); w.finish() }) {
			break
		}
		before := w.state()
		if before == nil || before.Released {
			continue
		}
		where := fmt.Sprintf("crash %d in %s", at, before.Phase)
		isNew := bytes.Equal(w.watchdog(), w.new)
		reserved := !w.idle()
		reached[before.Phase] = true
		reached["reserved, not recorded"] = reached["reserved, not recorded"] || before.Phase == watchdogRehearsed && reserved
		reached["recorded, not replaced"] = reached["recorded, not replaced"] || before.Phase == watchdogInstalling && !isNew

		w.bootImage(other)
		if slices.Contains([]string{watchdogStaged, watchdogRehearsing, watchdogRehearsed}, before.Phase) {
			if isNew {
				t.Fatalf("%s: the new version is installed", where)
			}
			w.endsNotStarted(other, where)
			continue
		}
		journal := w.storedJournal()
		for range 3 {
			w.timer()
			busy, err := w.e.TickWatchdog(t.Context())
			if !busy || err == nil || !strings.Contains(SafeReason(err), "boot SONiC-OS-one") {
				t.Fatalf("%s: %t %v", where, busy, err)
			}
		}
		if err := w.e.StageWatchdog(t.Context(), w.declared()); err == nil || !strings.Contains(err.Error(), "boot SONiC-OS-one") {
			t.Fatalf("staged in the other image: %v", err)
		}
		if err := w.e.watchdogBusy(); err == nil || !strings.Contains(err.Error(), "boot SONiC-OS-one") {
			t.Fatalf("a switchlet may be staged: %v", err)
		}
		if !bytes.Equal(w.watchdog(), w.old) || !bytes.Equal(w.storedJournal(), journal) || w.idle() == reserved {
			t.Fatalf("%s: the other image changed something", where)
		}
		if isNew && before.Phase != watchdogConfirmed && w.idle() {
			t.Fatalf("%s: transactions may start", where)
		}

		w.bootImage(other)
		if j := w.finish(); j.Phase == watchdogConfirmed && before.Phase != watchdogConfirmed {
			t.Fatalf("%s: %+v", where, j)
		}
	}
	for _, phase := range []string{watchdogStaged, watchdogRehearsing, watchdogRehearsed, "reserved, not recorded", "recorded, not replaced", watchdogInstalling, watchdogProving, watchdogRollingBack, watchdogRolledBack, watchdogConfirmed} {
		if !reached[phase] {
			t.Errorf("no crash in %s", phase)
		}
	}
}

// endsNotStarted checks that the running image ends an upgrade of the image in
// other without a file of either image, and that the same version is upgraded to
// afterwards: in the running image, or once the first one is back.
func (w *watchdogSwitch) endsNotStarted(other *otherImage, where string) {
	w.t.Helper()
	first, here := w.files(other.root), w.files(w.root)
	if err := w.e.watchdogBusy(); err == nil {
		w.t.Fatalf("%s: a switchlet may be staged before the end", where)
	}
	j := w.finish()
	if j.Phase != watchdogRolledBack || j.Reason != WatchdogNotStarted || j.final() || !strings.Contains(j.Detail, "another SONiC image") {
		w.t.Fatalf("%s: %+v", where, j)
	}
	if !maps.Equal(first, w.files(other.root)) || !maps.Equal(here, w.files(w.root)) {
		w.t.Fatalf("%s: a file of an image was changed", where)
	}
	// Ended means ended: no step begins it again.
	journal := w.storedJournal()
	for range 3 {
		if busy, err := w.e.TickWatchdog(w.t.Context()); busy || err != nil || !bytes.Equal(w.storedJournal(), journal) {
			w.t.Fatalf("%s: goes on: %t %v", where, busy, err)
		}
	}
	if w.failsPass {
		w.bootImage(other)
		if busy, err := w.e.TickWatchdog(w.t.Context()); busy || err != nil || !w.idle() || !bytes.Equal(w.watchdog(), w.old) {
			w.t.Fatalf("%s: the first image is not free: %t %v", where, busy, err)
		}
	}
	w.failsPass, w.rehearsed = false, false
	w.timer()
	w.stageNew()
	if j := w.finish(); j.Phase != watchdogConfirmed || j.Image != w.e.Policy.ImageSHA256 {
		w.t.Fatalf("%s: the same version again: %+v", where, j)
	}
}

// A power loss while the other image ends the upgrade: whichever image boots
// next completes the end.
func TestWatchdogNotStartedSurvivesACrash(t *testing.T) {
	for _, back := range []bool{false, true} {
		ended := false
		for at := 1; !ended && at < 20; at++ {
			w, other := newWatchdogSwitch(t), newOtherImage(t)
			w.stageNew()
			for w.state().Phase != watchdogRehearsed {
				if err := w.step(); err != nil {
					t.Fatal(err)
				}
			}
			// The power loss between the reservation and the record.
			if err := w.e.reserveWatchdog(w.state(), "Active"); err != nil {
				t.Fatal(err)
			}
			w.bootImage(other)
			ended = !w.runUntilCrash(at, func() { w.finish() })
			if back {
				w.bootImage(other)
			} else {
				w.powerLoss()
			}
			// Not finish: the program of the rehearsal may stay in the first image.
			for range 3 {
				if _, err := w.e.TickWatchdog(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			if j := w.state(); !j.Released || !w.idle() || j.Phase != watchdogRolledBack || j.Reason != WatchdogNotStarted || !bytes.Equal(w.watchdog(), w.old) {
				t.Fatalf("back %t, crash %d: %+v", back, at, j)
			}
		}
		if !ended {
			t.Fatal("does not end")
		}
	}
}

// What is not certain is not ended by another image.
func TestWatchdogUpgradeStaysOpenInDoubt(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*watchdogSwitch, *watchdogJournal)
		want   string
	}{
		"unknown phase":  {func(_ *watchdogSwitch, j *watchdogJournal) { j.Phase = "Other" }, "damaged"},
		"unknown reason": {func(_ *watchdogSwitch, j *watchdogJournal) { j.Phase, j.Reason = watchdogRolledBack, "Other" }, "boot SONiC-OS-one"},
		"proof failed": {func(_ *watchdogSwitch, j *watchdogJournal) {
			j.Phase, j.Reason = watchdogRolledBack, WatchdogProofFailed
		}, "boot SONiC-OS-one"},
		"no policy":    {func(w *watchdogSwitch, _ *watchdogJournal) { w.e.Policy.ImageSHA256 = "" }, "boot SONiC-OS-one"},
		"other policy": {func(w *watchdogSwitch, _ *watchdogJournal) { w.e.Policy.ImageSHA256 = strings.Repeat("a", 64) }, "boot SONiC-OS-one"},
		"image not readable": {func(w *watchdogSwitch, _ *watchdogJournal) {
			_ = os.Remove(filepath.Join(w.root, "etc/sonic/sonic_version.yml"))
		}, "boot SONiC-OS-one"},
	} {
		t.Run(name, func(t *testing.T) {
			w, other := newWatchdogSwitch(t), newOtherImage(t)
			w.stageNew()
			w.bootImage(other)
			j := w.state()
			tc.change(w, j)
			if err := w.e.saveWatchdog(j); err != nil {
				t.Fatal(err)
			}
			journal := w.storedJournal()
			for range 3 {
				if busy, err := w.e.TickWatchdog(t.Context()); !busy || err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("%t %v", busy, err)
				}
			}
			if !bytes.Equal(w.storedJournal(), journal) {
				t.Fatal("the journal was changed")
			}
		})
	}
}

// storedJournal is the journal on /host, byte by byte.
func (w *watchdogSwitch) storedJournal() []byte {
	w.t.Helper()
	data, err := os.ReadFile(filepath.Join(w.root, w.e.watchdogState("journal.json")))
	if err != nil {
		w.t.Fatal(err)
	}
	return data
}

// What an upgrade confirmed in one image says nothing about the file in the
// other, and is not forgotten when the other one is upgraded.
func TestWatchdogKeptPerImage(t *testing.T) {
	w, other := newWatchdogSwitch(t), newOtherImage(t)
	w.stageNew()
	if j := w.finish(); j.Phase != watchdogConfirmed {
		t.Fatalf("%+v", j)
	}
	w.bootImage(other)
	w.timer()
	own := w.watchdog()
	w.write(watchdogPath, w.new, 0o755)
	if w.e.knownWatchdog(w.state(), Digest(w.new)) {
		t.Fatal("a file that nobody confirmed in this image is known")
	}
	w.write(watchdogPath, own, 0o755)
	// The same generation: it is not installed here yet.
	w.rehearsed = false
	w.stageNew()
	if j := w.finish(); j.Phase != watchdogConfirmed || len(j.Kept) != 2 {
		t.Fatalf("%+v", j)
	}
	w.stageNew()
	if !w.state().Released {
		t.Fatal("a confirmed release was staged again")
	}
	w.bootImage(other)
	w.timer()
	if !w.e.knownWatchdog(w.state(), Digest(w.watchdog())) {
		t.Fatal("the version confirmed in the first image is forgotten")
	}
}

// No upgrade begins while a transaction is in flight, and the wait is bounded.
func TestWatchdogUpgradeWaitsForATransaction(t *testing.T) {
	for name, when := range map[string]string{"before the rehearsal": watchdogStaged, "after the rehearsal": watchdogRehearsed} {
		t.Run(name, func(t *testing.T) {
			w := newWatchdogSwitch(t)
			w.stageNew()
			if when == watchdogRehearsed {
				if err := w.step(); err != nil {
					t.Fatal(err)
				}
			}
			w.transaction()
			for range 5 {
				if err := w.step(); err != nil {
					t.Fatal(err)
				}
			}
			if j := w.state(); j.Phase != when || !w.idle() || !bytes.Equal(w.watchdog(), w.old) {
				t.Fatalf("went on during a transaction: %+v", j)
			}
			w.noTransaction()
			if j := w.finish(); j.Phase != watchdogConfirmed {
				t.Fatalf("%+v", j)
			}

			w = newWatchdogSwitch(t)
			w.stageNew()
			if when == watchdogRehearsed {
				if err := w.step(); err != nil {
					t.Fatal(err)
				}
			}
			w.transaction()
			j := w.finish()
			if j.Phase != watchdogRolledBack || j.Reason != WatchdogNotStarted || j.final() {
				t.Fatalf("%+v", j)
			}
			// It did not fail, so the same generation may be asked for again.
			w.noTransaction()
			w.stageNew()
			if j := w.finish(); j.Phase != watchdogConfirmed {
				t.Fatalf("%+v", j)
			}
		})
	}
}

// A transaction that appears in spite of the reservation is left to the
// previous version, although the writer fence is closed.
func TestWatchdogProofEndsWithATransaction(t *testing.T) {
	w := newWatchdogSwitch(t)
	w.stageNew()
	for w.state().Phase != watchdogProving {
		if err := w.step(); err != nil {
			t.Fatal(err)
		}
	}
	w.transaction()
	if err := w.step(); err != nil {
		t.Fatal(err)
	}
	if j := w.state(); j.Phase != watchdogRollingBack || !bytes.Equal(w.watchdog(), w.old) {
		t.Fatalf("%+v", j)
	}
	w.noTransaction()
	if j := w.finish(); j.Phase != watchdogRolledBack || j.Reason != WatchdogProofFailed {
		t.Fatalf("%+v", j)
	}
}

// Without a good copy of the previous version the upgrade stops, says so, and
// keeps transactions out.
func TestWatchdogRollbackWithADamagedCopyStops(t *testing.T) {
	w := newWatchdogSwitch(t)
	w.failsPass = true
	w.stageNew()
	for w.state().Phase != watchdogProving {
		if err := w.step(); err != nil {
			t.Fatal(err)
		}
	}
	w.write(w.e.watchdogState("old"), []byte("x"), 0o600)
	for range 100 {
		if err := w.step(); err == nil || !strings.Contains(err.Error(), "ONIE") {
			t.Fatalf("%v", err)
		}
	}
	if j := w.state(); j.Phase != watchdogRollingBack || j.Reason != WatchdogPreviousDamaged || w.idle() {
		t.Fatalf("%+v", j)
	}
}

func TestWatchdogUpgradeKeepsAChangeBySomebodyElse(t *testing.T) {
	w := newWatchdogSwitch(t)
	w.stageNew()
	if err := w.step(); err != nil {
		t.Fatal(err)
	}
	foreign := []byte("built by hand")
	w.write(watchdogPath, foreign, 0o755)
	if _, err := w.e.TickWatchdog(t.Context()); err != nil {
		t.Fatal(err)
	}
	if j := w.state(); j.Phase != watchdogConflict || !w.idle() || !bytes.Equal(w.watchdog(), foreign) {
		t.Fatalf("%+v", j)
	}
}

func TestWatchdogStagingRefusals(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*watchdogSwitch)
		want   string
	}{
		"foreign binary":     {func(w *watchdogSwitch) { w.write(watchdogPath, []byte("x"), 0o755) }, "neither installed by ZTP"},
		"units":              {func(w *watchdogSwitch) { w.unitsErr = errors.New("drop-in") }, "drop-in"},
		"last pass failed":   {func(w *watchdogSwitch) { w.pass.Good = false }, "last pass"},
		"old heartbeat":      {func(w *watchdogSwitch) { w.uptime += time.Hour }, "does not work"},
		"other boot":         {func(w *watchdogSwitch) { w.boot = "other" }, "does not work"},
		"same version":       {func(w *watchdogSwitch) { w.new = w.old }, "installed already"},
		"not fetched":        {func(w *watchdogSwitch) { w.new = append(w.new, 'x') }, ""},
		"cannot rehearse":    {func(w *watchdogSwitch) { w.new = append(testELF(), 'x'); w.store(w.new) }, "cannot be rehearsed"},
		"no executable":      {func(w *watchdogSwitch) { w.new = []byte(rehearsal.Protocol); w.store(w.new) }, "not a valid ELF"},
		"not provisioned":    {func(w *watchdogSwitch) { w.write(supervisorUnitPath, []byte("x"), 0o644) }, "supervisor unit"},
		"damaged journal":    {func(w *watchdogSwitch) { w.damage() }, "damaged"},
		"reservation":        {func(w *watchdogSwitch) { w.reserveForeign() }, "reservation"},
		"switchlet upgrade":  {func(w *watchdogSwitch) { w.stageSwitchlet() }, "switchlet is in flight"},
		"unknown image":      {func(w *watchdogSwitch) { w.e.Policy.ImageSHA256 = "" }, "image"},
		"invalid generation": {func(w *watchdogSwitch) { w.gen = 0 }, "invalid"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWatchdogSwitch(t)
			tc.change(w)
			err := w.e.StageWatchdog(t.Context(), w.declared())
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
			if _, err := os.Lstat(filepath.Join(w.root, w.e.watchdogState("new"))); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("staged all the same: %v", err)
			}
		})
	}
}

func (w *watchdogSwitch) damage() {
	if err := os.MkdirAll(filepath.Join(w.root, w.e.watchdogState("")), 0o700); err != nil {
		w.t.Fatal(err)
	}
	w.write(w.e.watchdogState("journal.json"), []byte("{}"), 0o600)
}

func (w *watchdogSwitch) reserveForeign() {
	if err := artifactstate.Store(w.e.reservationDir(), artifactstate.Reservation{Version: 1, Owner: "other", Token: strings.Repeat("b", 32), Manifest: strings.Repeat("c", 64), Phase: "Active"}); err != nil {
		w.t.Fatal(err)
	}
}

func (w *watchdogSwitch) stageSwitchlet() {
	data := release(w.fakeSwitch, "v2")
	w.store(data)
	if _, err := w.request(data); err != nil {
		w.t.Fatal(err)
	}
	w.store(w.new)
}

// The two programs are never replaced at the same time.
func TestSwitchletUpgradeWaitsForTheWatchdog(t *testing.T) {
	w := newWatchdogSwitch(t)
	data := release(w.fakeSwitch, "v2")
	w.stageNew()
	for !w.state().Released {
		w.store(data)
		if s, err := w.request(data); err == nil || !strings.Contains(err.Error(), "rollback watchdog is in flight") {
			t.Fatalf("staged a switchlet in %s: %+v %v", w.state().Phase, s, err)
		}
		if err := w.step(); err != nil {
			t.Fatal(err)
		}
	}
	w.store(data)
	if _, err := w.request(data); err != nil {
		t.Fatal(err)
	}
	w.damage()
	if err := w.e.watchdogBusy(); err == nil {
		t.Fatal("an unreadable journal counts as no upgrade")
	}
}

func TestWatchdogReleaseOrder(t *testing.T) {
	r := WatchdogRelease{Owner: "a", Generation: 2, SHA256: "new"}
	lost := watchdogJournal{Owner: "a", Generation: 2, SHA256: "new", Phase: watchdogConfirmed, Released: true}
	if again, err := r.replaces(&lost, "other"); again || err != nil {
		t.Errorf("confirmed, but not installed here: %v %v", again, err)
	}
	for name, tc := range map[string]struct {
		old   watchdogJournal
		again bool
		fails bool
	}{
		"in flight":        {watchdogJournal{Owner: "a", Generation: 2, SHA256: "new", Phase: watchdogProving}, true, false},
		"failed":           {watchdogJournal{Owner: "a", Generation: 2, SHA256: "new", Phase: watchdogRolledBack, Reason: WatchdogProofFailed, Released: true}, true, false},
		"confirmed":        {watchdogJournal{Owner: "a", Generation: 2, SHA256: "new", Phase: watchdogConfirmed, Released: true}, true, false},
		"not started":      {watchdogJournal{Owner: "a", Generation: 2, SHA256: "new", Phase: watchdogRolledBack, Reason: WatchdogNotStarted, Released: true}, false, false},
		"changed":          {watchdogJournal{Owner: "a", Generation: 2, SHA256: "x", Phase: watchdogConfirmed, Released: true}, false, true},
		"newer before":     {watchdogJournal{Owner: "a", Generation: 3, SHA256: "x", Phase: watchdogConfirmed, Released: true}, false, true},
		"failed before":    {watchdogJournal{Owner: "a", Generation: 1, SHA256: "new", Phase: watchdogRolledBack, Reason: WatchdogProofFailed, Released: true}, false, false},
		"other owner":      {watchdogJournal{Owner: "b", Generation: 9, SHA256: "x", Phase: watchdogConfirmed, Released: true}, false, false},
		"other, in flight": {watchdogJournal{Owner: "b", Generation: 1, SHA256: "x", Phase: watchdogProving}, false, true},
	} {
		if again, err := r.replaces(&tc.old, "new"); again != tc.again || (err != nil) != tc.fails {
			t.Errorf("%s: %v %v", name, again, err)
		}
	}
}
