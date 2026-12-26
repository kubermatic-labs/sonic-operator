// SPDX-License-Identifier: Apache-2.0
package artifact

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kubermatic-labs/sonic-operator/internal/agent/artifactstate"
)

func switchletOptions(serial string) *AgentOptions {
	return &AgentOptions{HostGuard: true, Transactions: true, Ownership: true, ContainerAccess: true, WriteCeiling: []string{"base", "network"}, Switchlet: &SwitchletOptions{SerialNumber: serial}}
}

// fakeSwitch is a switch whose agent service is simulated: a restart starts a
// process of the installed binary, unless that is crashing.
type fakeSwitch struct {
	t        *testing.T
	e        *Engine
	root     string
	oldBin   []byte
	b        Bundle
	pid      int
	boot     string
	uptime   time.Duration
	crashing bool // the candidate does not stay up
	restarts int
	running  []byte // what the main process executes
}

const switchletUnitFile = "etc/systemd/system/sonic-operator-agent.service"

func newFakeSwitch(t *testing.T) *fakeSwitch {
	t.Helper()
	e, root := testEngine(t)
	seed, _ := hostBootstrapV2Fixture(t)
	elf := seed.Bootstrap.Supervisor
	oldBin := append(bytes.Clone(elf), []byte("old "+SwitchletProofProtocol)...)
	newBin := append(bytes.Clone(elf), []byte("new "+SwitchletProofProtocol)...)
	f := &fakeSwitch{t: t, root: root, oldBin: oldBin, pid: 100, boot: "boot-1", uptime: time.Hour, running: oldBin}
	f.b = Bundle{Owner: "switch-uid", Target: "leaf1", Generation: 1, Baseline: "test-baseline", Bootstrap: seed.Bootstrap, Agent: switchletOptions("ABC123"),
		Files: []File{{Slot: "AgentBinary", Data: newBin, SHA256: Digest(newBin)}}}
	unit, err := AgentUnit(*switchletOptions("ABC123"))
	if err != nil {
		t.Fatal(err)
	}
	f.write("usr/local/sbin/sonic-operator-agent", oldBin, 0755)
	f.write(switchletUnitFile, unit, 0644)
	e.Policy.AgentBuilds = map[string]ReleaseBuild{Digest(oldBin): testReleaseBuild(), Digest(newBin): testReleaseBuild()}
	f.attach(e)
	return f
}

func (f *fakeSwitch) attach(e *Engine) {
	f.e = e
	e.BootID = func() string { return f.boot }
	e.Uptime = func() time.Duration { return f.uptime }
	e.ProcessID = func() string {
		if f.pid == 0 {
			return ""
		}
		return fmt.Sprint(f.pid)
	}
	e.DeferActivation = true
	e.Activate = func() error { f.restart(); return nil }
	e.Health = func() error {
		if f.pid == 0 || !bytes.Equal(f.running, f.installed()) {
			return errors.New("running and installed agent executables differ")
		}
		return nil
	}
}

func (f *fakeSwitch) restart() {
	f.restarts++
	f.running = f.installed()
	f.pid = 100 + f.restarts
	if f.crashing && bytes.Equal(f.running, f.b.Files[0].Data) {
		f.pid = 0
	}
}

func (f *fakeSwitch) write(p string, data []byte, mode os.FileMode) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.root, p), data, mode); err != nil {
		f.t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(f.root, p), mode); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fakeSwitch) installed() []byte {
	f.t.Helper()
	data, err := os.ReadFile(filepath.Join(f.root, "usr/local/sbin/sonic-operator-agent"))
	if err != nil {
		f.t.Fatal(err)
	}
	return data
}

// reopen is a crash of the supervisor.
func (f *fakeSwitch) reopen() {
	f.t.Helper()
	policy := f.e.Policy
	f.e.Close()
	e, err := Open(f.root, "/host/artifacts", policy, func() error { return nil }, func() error { return nil })
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(e.Close)
	f.attach(e)
}

// reboot is a power loss. The supervisor starts before the agent service,
// which systemd starts later (restart).
func (f *fakeSwitch) reboot() {
	f.boot += "+"
	f.uptime = time.Minute
	f.pid, f.running = 0, nil
	f.reopen()
}

func (f *fakeSwitch) stage() {
	f.t.Helper()
	if _, err := f.e.Ensure(f.b, time.Now()); err != nil {
		f.t.Fatalf("stage: %v", err)
	}
}

func (f *fakeSwitch) tick(n int) {
	f.t.Helper()
	for range n {
		if err := f.e.Tick(time.Now()); err != nil {
			f.t.Fatalf("tick: %v", err)
		}
	}
}

func (f *fakeSwitch) journal() *journal {
	f.t.Helper()
	j, err := f.e.load()
	if err != nil || j == nil {
		f.t.Fatalf("journal: %+v %v", j, err)
	}
	return j
}

func (f *fakeSwitch) report(pid int, reached bool) (*SwitchletUpgrade, error) {
	return f.e.SwitchletReport(f.t.Context(), fmt.Sprint(pid), SwitchletReport{Protocol: SwitchletProofProtocol, Reached: reached}, time.Now())
}

func (f *fakeSwitch) timeout() { f.uptime += 6 * time.Minute; f.tick(3) }

func (f *fakeSwitch) wantOld() {
	f.t.Helper()
	unit, _ := AgentUnit(*switchletOptions("ABC123"))
	got, err := os.ReadFile(filepath.Join(f.root, switchletUnitFile))
	if err != nil || !bytes.Equal(got, unit) {
		f.t.Fatalf("previous unit not installed: %v", err)
	}
	if !bytes.Equal(f.installed(), f.oldBin) || !bytes.Equal(f.running, f.oldBin) || f.pid == 0 {
		f.t.Fatal("the previous version is not installed and running")
	}
	if r, err := artifactstate.Read(f.e.reservationDir()); err != nil || (r != nil && r.Phase != "Idle") {
		f.t.Fatalf("reservation still held: %+v %v", r, err)
	}
}

// The new version confirms itself, and nobody else can: not the process that
// is replaced, not another process, and not the request a manager sends.
func TestSwitchletUpgradeIsConfirmedByTheCandidateOnly(t *testing.T) {
	f := newFakeSwitch(t)
	old := f.pid
	f.stage()
	f.tick(1) // installs
	if r, err := artifactstate.Read(f.e.reservationDir()); err != nil || r == nil || r.Phase != "Active" {
		t.Fatalf("no reservation keeps transactions out during the upgrade: %+v %v", r, err)
	}
	if u, err := f.report(old, true); err != nil || u.Settled || u.Wanted || f.journal().Phase != "Activating" {
		t.Fatalf("before the restart: %+v %v", u, err)
	}
	f.tick(1) // restarts
	j := f.journal()
	if j.Phase != "AwaitingConfirmation" || f.pid == old {
		t.Fatalf("not awaiting the proof: %s", j.Phase)
	}
	if _, err := f.e.Confirm(f.b, j.Token, time.Now()); err == nil {
		t.Fatal("confirmed by a request that is not the switchlet's")
	}
	if _, err := f.report(old, true); !errors.Is(err, errNotTheSwitchlet) {
		t.Fatalf("report of another process accepted: %v", err)
	}
	if u, err := f.report(f.pid, false); err != nil || !u.Wanted || u.Settled {
		t.Fatalf("no proof requested: %+v %v", u, err)
	}
	if f.journal().Phase != "AwaitingConfirmation" {
		t.Fatal("confirmed without kube-apiserver having been reached")
	}
	u, err := f.report(f.pid, true)
	if err != nil || u.Phase != "Confirmed" || !u.Settled {
		t.Fatalf("not confirmed: %+v %v", u, err)
	}
	f.uptime += time.Hour
	f.tick(3)
	if !bytes.Equal(f.installed(), f.b.Files[0].Data) || f.restarts != 1 {
		t.Fatal("confirmed version not kept")
	}
	if r, err := artifactstate.Read(f.e.reservationDir()); err != nil || r.Phase != "Idle" {
		t.Fatalf("reservation still held: %+v %v", r, err)
	}
	f.reboot()
	if err := f.e.RestoreBoot(); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(f.installed(), f.b.Files[0].Data) {
		t.Fatal("confirmed version lost with a reboot")
	}
}

// systemctl returns before the old process ends. While that still runs, also
// if it was started after staging, it cannot confirm the version that
// replaces it.
func TestReplacedSwitchletCannotConfirmItsSuccessor(t *testing.T) {
	f := newFakeSwitch(t)
	f.stage()
	f.pid = 77                                 // the old version restarted while the upgrade waited
	f.e.Activate = func() error { return nil } // the restart is still queued
	f.e.Health = func() error { return nil }   // even if Health were fooled
	f.tick(2)
	if u, err := f.report(77, true); err != nil || u.Wanted || u.Phase != "AwaitingConfirmation" {
		t.Fatalf("the replaced process was asked for or gave the proof: %+v %v", u, err)
	}
	f.attach(f.e)
	f.restart()
	if u, err := f.report(f.pid, true); err != nil || u.Phase != "Confirmed" {
		t.Fatalf("%+v %v", u, err)
	}
}

// The report counts only when the main process runs the candidate.
func TestSwitchletProofNeedsTheInstalledExecutable(t *testing.T) {
	f := newFakeSwitch(t)
	f.stage()
	f.tick(2)
	f.running = f.oldBin
	if _, err := f.report(f.pid, true); err == nil || f.journal().Phase != "AwaitingConfirmation" {
		t.Fatalf("an unverified process confirmed the candidate: %v", err)
	}
}

// A candidate that does not stay up is rolled back without anybody's help and
// not installed again.
func TestCrashingSwitchletIsRolledBackAndCondemned(t *testing.T) {
	f := newFakeSwitch(t)
	f.crashing = true
	f.stage()
	f.tick(2)
	f.timeout()
	f.wantOld()
	j := f.journal()
	if j.Phase != "RolledBack" || j.Reason != "HealthUnverified" || j.Unproven {
		t.Fatalf("failure not reported: %s %s", j.Phase, j.Reason)
	}
	if u, err := f.report(f.pid, true); err != nil || !u.Settled || u.Phase != "RolledBack" || u.Reason != "HealthUnverified" {
		t.Fatalf("the restored version does not learn of the failure: %+v %v", u, err)
	}
	if _, err := f.e.Ensure(f.b, time.Now()); err == nil || !strings.Contains(err.Error(), "new generation") {
		t.Fatalf("failed candidate staged again: %v", err)
	}
	f.b.Generation++
	f.stage()
}

// An outage of kube-apiserver during the confirmation rolls back, but does not
// condemn the version: it is tried again once the previous version reaches
// kube-apiserver, and not before, however often it is requested.
func TestOutageDuringTheProofDoesNotCondemnTheVersion(t *testing.T) {
	f := newFakeSwitch(t)
	f.stage()
	f.tick(2)
	f.timeout()
	f.wantOld()
	if j := f.journal(); j.Reason != reasonUnproven || !j.Unproven {
		t.Fatalf("%+v", j)
	}
	for range 5 {
		if _, err := f.e.Ensure(f.b, time.Now()); err == nil || !strings.Contains(err.Error(), "has not reached kube-apiserver") {
			t.Fatalf("installed again during the outage: %v", err)
		}
	}
	if u, err := f.report(f.pid, false); err != nil || !u.Wanted {
		t.Fatalf("the restored version is not asked: %+v %v", u, err)
	}
	f.reopen() // The verdict survives a restart of the supervisor.
	if u, err := f.report(f.pid, true); err != nil || !u.Settled {
		t.Fatalf("%+v %v", u, err)
	}
	f.stage()
	f.tick(2)
	if u, err := f.report(f.pid, true); err != nil || u.Phase != "Confirmed" || u.Attempt != 2 {
		t.Fatalf("not confirmed after the outage: %+v %v", u, err)
	}
}

// A version that runs but never reaches kube-apiserver is given up.
func TestUnprovenSwitchletIsNotRetriedForever(t *testing.T) {
	f := newFakeSwitch(t)
	for attempt := 1; attempt <= maxSwitchletAttempts; attempt++ {
		f.stage()
		f.tick(2)
		f.timeout()
		f.wantOld()
		if j := f.journal(); j.Attempt != attempt {
			t.Fatalf("attempt %d counted as %d", attempt, j.Attempt)
		}
		if _, err := f.report(f.pid, true); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.e.Ensure(f.b, time.Now()); err == nil || !strings.Contains(err.Error(), "not proven in 3 attempts") {
		t.Fatalf("still retried: %v", err)
	}
}

// Waiting for another writer longer than the deadline installs nothing and
// costs no attempt, and the time for the proof starts with the installation.
func TestSwitchletUpgradeWaitsForATransactionInFlight(t *testing.T) {
	f := newFakeSwitch(t)
	busy := true
	f.e.MutationGuard = func(_ context.Context, action func() error) error {
		if busy {
			return fmt.Errorf("%w: SwitchConfig transaction", artifactstate.ErrForeignPending)
		}
		return action()
	}
	f.stage()
	f.uptime += 4 * time.Minute
	if err := f.e.Tick(time.Now()); !errors.Is(err, artifactstate.ErrForeignPending) || f.restarts != 0 || !bytes.Equal(f.installed(), f.oldBin) {
		t.Fatalf("installed during a transaction: %v", err)
	}
	busy = false
	f.tick(2)
	f.uptime += 4 * time.Minute
	f.tick(1)
	if u, err := f.report(f.pid, true); err != nil || u.Phase != "Confirmed" {
		t.Fatalf("the wait was taken from the time for the proof: %+v %v", u, err)
	}

	f = newFakeSwitch(t)
	f.stage()
	f.uptime += time.Hour
	f.tick(2)
	if f.restarts != 0 || f.journal().Attempt != 0 {
		t.Fatal("an expired wait installed or counted")
	}
	f.stage()
	if f.journal().Attempt != 1 {
		t.Fatal("the first installation is not the first attempt")
	}
}

// A crash of the supervisor or a power loss after any durable step ends with
// one working version: the previous one, or the new one if it was confirmed.
func TestSwitchletUpgradeSurvivesACrashAtEveryStep(t *testing.T) {
	steps := map[string]func(*fakeSwitch){
		"staged": func(f *fakeSwitch) {},
		"unit and binary half installed": func(f *fakeSwitch) {
			j := f.journal()
			if err := f.e.reserve(j); err != nil {
				t.Fatal(err)
			}
			j.Phase = "Installing"
			if err := f.e.save(j); err != nil {
				t.Fatal(err)
			}
			f.write("usr/local/sbin/sonic-operator-agent", f.b.Files[0].Data, 0755)
		},
		"installed": func(f *fakeSwitch) { f.tick(1) },
		"restarted": func(f *fakeSwitch) { f.tick(2) },
		"timed out": func(f *fakeSwitch) { f.tick(2); f.uptime += 6 * time.Minute },
		"rolling back": func(f *fakeSwitch) {
			f.tick(2)
			f.uptime += 6 * time.Minute
			f.e.Activate = func() error { return errors.New("interrupted") }
			if err := f.e.Tick(time.Now()); err == nil || f.journal().Phase != "RollingBack" {
				t.Fatalf("not interrupted: %v", err)
			}
		},
		"rolled back": func(f *fakeSwitch) { f.tick(2); f.timeout() },
	}
	for name, reach := range steps {
		for crash, do := range map[string]func(*fakeSwitch){"supervisor crash": (*fakeSwitch).reopen, "power loss": (*fakeSwitch).reboot} {
			t.Run(name+"/"+crash, func(t *testing.T) {
				f := newFakeSwitch(t)
				f.stage()
				reach(f)
				do(f)
				f.tick(1)
				if f.pid == 0 {
					f.restart()
				}
				f.tick(3)
				f.uptime += 6 * time.Minute // nobody proves anything
				f.tick(4)
				j := f.journal()
				if j.Phase != "RolledBack" {
					t.Fatalf("not settled: %s %s", j.Phase, j.Reason)
				}
				f.wantOld()
				if !j.Unproven || j.Attempt > 1 {
					t.Fatalf("a crash condemned the version: %+v", j)
				}
			})
		}
	}
	t.Run("confirmed/power loss", func(t *testing.T) {
		f := newFakeSwitch(t)
		f.stage()
		f.tick(2)
		if _, err := f.report(f.pid, true); err != nil {
			t.Fatal(err)
		}
		f.reboot()
		f.restart()
		f.tick(3)
		if !bytes.Equal(f.installed(), f.b.Files[0].Data) || !bytes.Equal(f.running, f.b.Files[0].Data) {
			t.Fatal("confirmed version not running")
		}
	})
}

// Bytes that do not have the declared digest are neither staged nor, when the
// staged copy changes on disk, installed or started.
func TestSwitchletDigestIsCheckedBeforeAnythingRuns(t *testing.T) {
	f := newFakeSwitch(t)
	bad := f.b
	bad.Files = []File{{Slot: "AgentBinary", SHA256: f.b.Files[0].SHA256, Data: append(bytes.Clone(f.b.Files[0].Data), 'x')}}
	if _, err := f.e.Ensure(bad, time.Now()); err == nil {
		t.Fatal("wrong content staged")
	}
	f.stage()
	if err := os.WriteFile(filepath.Join(f.root, f.e.storage(f.journal(), "new", 0)), []byte("tampered"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := f.e.Tick(time.Now()); err == nil {
		t.Fatal("tampered candidate accepted")
	}
	if f.restarts != 0 || !bytes.Equal(f.installed(), f.oldBin) {
		t.Fatal("tampered candidate installed")
	}
}

func TestSwitchletUpgradeRefusals(t *testing.T) {
	ztpUnit := []byte("[Service]\nExecStart=/usr/local/sbin/sonic-operator-agent --switchlet --switchlet-serial-number=ABC123 --write-ceiling=base\n")
	pushUnit, _ := AgentUnit(AgentOptions{BindAddress: "192.0.2.1", Port: 50051, Artifacts: true, HostGuard: true})
	for name, tc := range map[string]struct {
		change func(*fakeSwitch)
		want   string
	}{
		"installed by ZTP":     {func(f *fakeSwitch) { f.write(switchletUnitFile, ztpUnit, 0644) }, "running ZTP again"},
		"push agent installed": {func(f *fakeSwitch) { f.write(switchletUnitFile, pushUnit, 0644) }, "reprovision the switch"},
		"push agent as next": {func(f *fakeSwitch) {
			f.b.Agent = &AgentOptions{BindAddress: "192.0.2.1", Port: 50051, Artifacts: true, HostGuard: true}
		}, "reprovision the switch"},
		"other serial":          {func(f *fakeSwitch) { f.b.Agent = switchletOptions("OTHER") }, "serial number"},
		"no previous version":   {func(f *fakeSwitch) { _ = os.Remove(filepath.Join(f.root, "usr/local/sbin/sonic-operator-agent")) }, "protected old agent input"},
		"binary not accepted":   {func(f *fakeSwitch) { delete(f.e.Policy.AgentBuilds, f.b.Files[0].SHA256) }, "accepted release floor"},
		"previous not accepted": {func(f *fakeSwitch) { delete(f.e.Policy.AgentBuilds, Digest(f.oldBin)) }, "accepted release floor"},
		"candidate has no proof": {func(f *fakeSwitch) {
			data := f.b.Bootstrap.Supervisor
			f.b.Files = []File{{Slot: "AgentBinary", Data: data, SHA256: Digest(data)}}
			f.e.Policy.AgentBuilds[Digest(data)] = testReleaseBuild()
		}, "cannot prove itself"},
		"another slot": {func(f *fakeSwitch) { f.b.Files = append(f.b.Files, testBundle().Files...) }, "exactly the slot AgentBinary"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeSwitch(t)
			tc.change(f)
			_, err := f.e.Ensure(f.b, time.Now())
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
			if SafeReason(err) != err.Error() {
				t.Fatalf("the reason does not reach the caller: %q", SafeReason(err))
			}
			if j, err := f.e.load(); err != nil || j != nil {
				t.Fatalf("staged: %+v %v", j, err)
			}
		})
	}
	if err := agentUnitTransition(switchletOptions("ABC123"), ztpUnit); !errors.Is(err, errForeignSwitchletUnit) {
		t.Fatalf("preflight accepts the unit of ZTP: %v", err)
	}
	unit, _ := AgentUnit(*switchletOptions("ABC123"))
	if err := agentUnitTransition(switchletOptions("ABC123"), unit); err != nil {
		t.Fatal(err)
	}
}

// The supervisor takes the caller's process id from the socket, not from the
// request.
func TestSwitchletReportOverTheSocket(t *testing.T) {
	f := newFakeSwitch(t)
	f.stage()
	f.tick(2)
	listener, err := net.Listen("unix", filepath.Join(t.TempDir(), "s"))
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: f.e, ConnContext: PeerContext, ReadHeaderTimeout: time.Second}
	go func() { _ = server.Serve(listener) }()
	defer func() { _ = server.Close() }()
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", listener.Addr().String())
	}}}
	post := func(body string) (int, SwitchletUpgrade) {
		r, err := client.Post("http://supervisor"+switchletProofPath, "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = r.Body.Close() }()
		var u SwitchletUpgrade
		_ = json.NewDecoder(r.Body).Decode(&u)
		return r.StatusCode, u
	}
	proof := `{"protocol":"` + SwitchletProofProtocol + `","reached":true}`
	if code, _ := post(proof); code != http.StatusConflict {
		t.Fatalf("a process that is not the agent service was accepted: %d", code)
	}
	if code, _ := post(`{"protocol":"` + SwitchletProofProtocol + `","reached":true,"pid":"101"}`); code != http.StatusBadRequest {
		t.Fatalf("unknown field accepted: %d", code)
	}
	if code, _ := post(`{"protocol":"other","reached":true}`); code != http.StatusConflict {
		t.Fatalf("unknown protocol accepted: %d", code)
	}
	f.e.mu.Lock()
	f.pid = os.Getpid()
	f.e.mu.Unlock()
	if code, u := post(proof); code != http.StatusOK || u.Phase != "Confirmed" {
		t.Fatalf("%d %+v", code, u)
	}
}
