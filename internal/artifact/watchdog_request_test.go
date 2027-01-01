// SPDX-License-Identifier: Apache-2.0
package artifact

import (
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
)

func (w *watchdogSwitch) ask(r WatchdogRequest) (*WatchdogState, error) {
	r.Protocol = WatchdogUpgradeProtocol
	return w.e.WatchdogRequest(w.t.Context(), fmt.Sprint(w.pid), r)
}

func (w *watchdogSwitch) watchdogRequest() WatchdogRequest {
	return WatchdogRequest{Owner: w.uid, Target: "leaf1", Generation: w.gen, SHA256: Digest(w.new)}
}

func TestWatchdogRequest(t *testing.T) {
	w := newWatchdogSwitch(t)
	if s, err := w.ask(WatchdogRequest{}); err != nil || *s != (WatchdogState{Enabled: true, Settled: true, Installed: Digest(w.old)}) {
		t.Fatalf("%+v %v", s, err)
	}
	s, err := w.ask(w.watchdogRequest())
	if err != nil || s.Phase != watchdogStaged || s.Settled || s.Final || s.Owner != w.uid || s.Generation != 1 || s.SHA256 != Digest(w.new) {
		t.Fatalf("%+v %v", s, err)
	}
	// The end is reported as settled only once transactions may start.
	for {
		if err := w.step(); err != nil {
			t.Fatal(err)
		}
		if s, err = w.ask(WatchdogRequest{}); err != nil || s.Settled == !w.idle() && s.Phase == watchdogConfirmed {
			t.Fatalf("%+v %v", s, err)
		}
		if s.Settled {
			break
		}
	}
	if s.Phase != watchdogConfirmed || !s.Final || s.Installed != Digest(w.new) {
		t.Fatalf("%+v", s)
	}
}

// Another SONiC image reports which one to boot, and nothing as settled. Once
// the upgrade ended, a version that is not installed here is not final here.
func TestWatchdogRequestInAnotherImage(t *testing.T) {
	w, other := newWatchdogSwitch(t), newOtherImage(t)
	if _, err := w.ask(w.watchdogRequest()); err != nil {
		t.Fatal(err)
	}
	for w.state().Phase != watchdogProving {
		if err := w.step(); err != nil {
			t.Fatal(err)
		}
	}
	w.bootImage(other)
	w.pid = 1
	if s, err := w.ask(WatchdogRequest{}); err != nil || s.Settled || s.Final || s.Reason != WatchdogOtherImage || !strings.Contains(s.Detail, "boot SONiC-OS-one") {
		t.Fatalf("%+v %v", s, err)
	}
	if _, err := w.ask(w.watchdogRequest()); err == nil || !strings.Contains(err.Error(), "boot SONiC-OS-one") {
		t.Fatalf("%v", err)
	}

	// Nothing was installed: this image ends it, and takes the same request once.
	w, other = newWatchdogSwitch(t), newOtherImage(t)
	w.stageNew()
	w.bootImage(other)
	w.pid = 1
	if s, err := w.ask(WatchdogRequest{}); err != nil || s.Settled || s.Reason != "" {
		t.Fatalf("%+v %v", s, err)
	}
	w.finish()
	if s, err := w.ask(WatchdogRequest{}); err != nil || !s.Settled || s.Final || s.Phase != watchdogRolledBack || s.Reason != WatchdogNotStarted {
		t.Fatalf("%+v %v", s, err)
	}
	if s, err := w.ask(w.watchdogRequest()); err != nil || s.Phase != watchdogStaged || s.Settled {
		t.Fatalf("%+v %v", s, err)
	}
	if j := w.finish(); j.Phase != watchdogConfirmed {
		t.Fatalf("%+v", j)
	}

	w, other = newWatchdogSwitch(t), newOtherImage(t)
	w.stageNew()
	w.finish()
	if s, err := w.ask(WatchdogRequest{}); err != nil || !s.Final {
		t.Fatalf("%+v %v", s, err)
	}
	w.bootImage(other)
	w.pid = 1
	if s, err := w.ask(WatchdogRequest{}); err != nil || !s.Settled || s.Final || s.Phase != watchdogConfirmed {
		t.Fatalf("%+v %v", s, err)
	}
}

func TestWatchdogRequestRefusals(t *testing.T) {
	w := newWatchdogSwitch(t)
	if _, err := w.e.WatchdogRequest(t.Context(), fmt.Sprint(w.pid), WatchdogRequest{Protocol: "other"}); err == nil {
		t.Error("another protocol was accepted")
	}
	for _, pid := range []string{"", "1"} {
		if _, err := w.e.WatchdogRequest(t.Context(), pid, WatchdogRequest{Protocol: WatchdogUpgradeProtocol}); !errors.Is(err, errNotTheSwitchlet) {
			t.Errorf("process %q was accepted: %v", pid, err)
		}
	}
	w.e.Policy.SwitchletUpgrades = nil
	if s, err := w.ask(WatchdogRequest{}); err != nil || s.Enabled {
		t.Errorf("enabled without a policy: %+v %v", s, err)
	}
	if _, err := w.ask(w.watchdogRequest()); err == nil || w.state() != nil {
		t.Errorf("staged without a policy: %v", err)
	}
	w.damage()
	if _, err := w.ask(WatchdogRequest{}); err == nil {
		t.Error("an unreadable journal was reported as a state")
	}
}

// The socket tells an older supervisor from one that refuses.
func TestWatchdogRequestOverTheSocket(t *testing.T) {
	w := newWatchdogSwitch(t)
	socket := filepath.Join(t.TempDir(), "s")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: w.e, ConnContext: PeerContext, ReadHeaderTimeout: time.Second}
	go func() { _ = server.Serve(listener) }()
	defer func() { _ = server.Close() }()
	question := []byte(`{"protocol":"` + WatchdogUpgradeProtocol + `"}`)
	if _, err := postTo(t.Context(), socket, watchdogUpgradePath, question); err == nil || errors.Is(err, ErrUnsupportedRequest) || !strings.Contains(err.Error(), errNotTheSwitchlet.Error()) {
		t.Fatalf("a process that is not the switchlet service: %v", err)
	}
	if _, err := postTo(t.Context(), socket, "/watchdog/other", question); !errors.Is(err, ErrUnsupportedRequest) {
		t.Fatalf("%v", err)
	}
	if _, err := postTo(t.Context(), socket, watchdogUpgradePath, []byte(`{"x":1}`)); err == nil || errors.Is(err, ErrUnsupportedRequest) {
		t.Fatalf("unknown field: %v", err)
	}
	w.e.mu.Lock()
	w.pid = os.Getpid()
	w.e.mu.Unlock()
	raw, err := postTo(t.Context(), socket, watchdogUpgradePath, question)
	var s WatchdogState
	if err != nil || json.Unmarshal(raw, &s) != nil || !s.Enabled {
		t.Fatalf("%s %v", raw, err)
	}
}
