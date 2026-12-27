// SPDX-License-Identifier: Apache-2.0
package artifact

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"

	"golang.org/x/sys/unix"
)

// The confirmation of a switchlet upgrade.
//
// Nothing outside the switch can confirm it: a switchlet has no listener. The
// candidate proves itself: once it runs and has reached kube-apiserver over a
// new connection, it says so on the supervisor's socket. The supervisor does
// not believe that alone. It checks that the caller is the main process of the
// agent service, that this process started after the installation, and through
// Health that it executes the candidate's bytes with the candidate's command
// line. The version being replaced therefore cannot confirm its successor.
// Without the proof before the deadline the supervisor restores the previous
// version by itself.
//
// A missing proof does not say why: kube-apiserver may have been unreachable.
// Such a candidate is not condemned, but it is not installed again before the
// restored version reached kube-apiserver, and at most maxSwitchletAttempts
// times. So an outage costs one attempt however long it lasts, and a version
// that never works is given up. A candidate that is not running at the
// deadline is condemned at once.

// SwitchletProofProtocol names the proof. It is sent with every report and
// therefore compiled into every agent that can prove itself; the supervisor
// refuses to stage a switchlet binary without it, which could only time out.
const SwitchletProofProtocol = "SONIC-SWITCHLET-PROOF-V1"

const (
	maxSwitchletAttempts = 3
	switchletProofPath   = "/switchlet"

	reasonUnproven = "SwitchletUnproven"
)

// SwitchletReport is what the running switchlet tells the supervisor.
type SwitchletReport struct {
	Protocol string `json:"protocol"`
	// Reached says that this process reached kube-apiserver over a new
	// connection and wrote its report there.
	Reached bool `json:"reached,omitempty"`
}

// SwitchletUpgrade is the supervisor's answer.
type SwitchletUpgrade struct {
	// Phase is the phase of the last switchlet upgrade, empty without one.
	Phase  string `json:"phase,omitempty"`
	Reason string `json:"reason,omitempty"`
	// Attempt counts the installations of the same candidate.
	Attempt int `json:"attempt,omitempty"`
	// Wanted asks the caller to reach kube-apiserver and report again.
	Wanted bool `json:"wanted,omitempty"`
	// Settled says that nothing more is expected from this process.
	Settled bool `json:"settled,omitempty"`
}

var errNotTheSwitchlet = errors.New("the report is not from the main process of the installed agent service")

// stageSwitchlet completes the journal of a staged switchlet upgrade. old is
// the journal it replaces.
func (e *Engine) stageSwitchlet(j, old *journal, b Bundle) error {
	if b.Agent == nil || b.Agent.Switchlet == nil {
		return nil
	}
	for _, f := range b.Files {
		if f.Slot == "AgentBinary" && !bytes.Contains(f.Data, []byte(SwitchletProofProtocol)) {
			return fmt.Errorf("the candidate cannot prove itself to the supervisor; it is older than the switchlet upgrade and would always be rolled back")
		}
	}
	j.Switchlet, j.Attempt = true, 1
	if old != nil && old.Switchlet && old.Phase == "RolledBack" && old.Identity == j.Identity {
		j.Attempt = old.Attempt + 1
	}
	// The restart is part of the proof, also when the files are the
	// installed ones: only a process that started afterwards may confirm.
	j.RuntimeAgentDrift, j.Changed = true, true
	return nil
}

// restageable reports whether a rolled back candidate may be staged again.
func (j *journal) restageable() error {
	switch {
	case !j.Switchlet || !j.Unproven:
		return fmt.Errorf("candidate rolled back; declare a new generation")
	case j.Attempt >= maxSwitchletAttempts:
		return fmt.Errorf("the switchlet candidate was not proven in %d attempts and is not installed again; declare a new generation", j.Attempt)
	case !j.RestoredReached:
		return fmt.Errorf("the previous switchlet version has not reached kube-apiserver since the rollback; the candidate is not installed again before that")
	}
	return nil
}

// abandonStaged ends a staged candidate that was never installed, because
// another writer kept the switch until the deadline. That says nothing about
// a switchlet candidate and is not counted.
func (j *journal) abandonStaged() {
	j.Phase = "RolledBack"
	if j.Switchlet {
		j.Reason = reasonUnproven
		j.Unproven, j.RestoredReached, j.Attempt = true, true, j.Attempt-1
	}
}

// judgeSwitchlet records, before the rollback that tick starts for j, whether
// the candidate is condemned. The rollback saves it with its first write.
func (e *Engine) judgeSwitchlet(j *journal) {
	if !j.Switchlet {
		return
	}
	switch j.Phase {
	case "Installing", "Activating", "AwaitingConfirmation":
	default:
		return // Judged already, or not a rollback of the candidate.
	}
	otherBoot := e.BootID != nil && j.ActivationBootID != e.BootID()
	if j.Phase == "AwaitingConfirmation" && !otherBoot && e.Health() != nil {
		j.Reason = "HealthUnverified"
		return
	}
	// The candidate ran without a proof, or the supervisor or the switch
	// went down before it could give one.
	j.Unproven, j.Reason = true, reasonUnproven
}

// SwitchletReport handles one report of the process pid.
func (e *Engine) SwitchletReport(ctx context.Context, pid string, r SwitchletReport, now time.Time) (*SwitchletUpgrade, error) {
	if r.Protocol != SwitchletProofProtocol {
		return nil, fmt.Errorf("unsupported switchlet proof protocol")
	}
	if !r.Reached {
		return e.switchletReport(ctx, pid, r, now)
	}
	// A confirmation follows the same writer order as any other.
	if e.MutationGuard != nil {
		var out *SwitchletUpgrade
		err := e.MutationGuard(ctx, func() error { var err error; out, err = e.switchletReport(ctx, pid, r, now); return err })
		return out, err
	}
	return e.switchletReport(ctx, pid, r, now)
}

func (e *Engine) switchletReport(ctx context.Context, pid string, r SwitchletReport, now time.Time) (*SwitchletUpgrade, error) {
	if err := e.mu.LockContext(ctx); err != nil {
		return nil, err
	}
	defer e.mu.Unlock()
	defer e.bindRequest(ctx)()
	if e.ProcessID == nil || pid == "" || pid != e.ProcessID() {
		return nil, errNotTheSwitchlet
	}
	j, err := e.load()
	if err != nil {
		return nil, err
	}
	if j == nil || !j.Switchlet {
		return &SwitchletUpgrade{Settled: true}, nil
	}
	awaiting := j.Phase == "AwaitingConfirmation" && pid != j.PreviousPID
	restored := j.Phase == "RolledBack" && j.Unproven && !j.RestoredReached
	if r.Reached && awaiting {
		if err := e.confirmProven(j, now); err != nil {
			return nil, err
		}
		awaiting = false
	}
	if r.Reached && restored {
		j.RestoredReached = true
		if err := e.save(j); err != nil {
			return nil, err
		}
		restored = false
	}
	out := &SwitchletUpgrade{Phase: j.Phase, Reason: j.Reason, Attempt: j.Attempt, Wanted: awaiting || restored}
	out.Settled = !out.Wanted && (j.Phase == "Confirmed" || j.Phase == "RolledBack" || j.Phase == "Conflict")
	return out, nil
}

// confirmProven confirms the candidate of j, whose main process reported. The
// caller holds e.mu.
func (e *Engine) confirmProven(j *journal, now time.Time) error {
	started := time.Now()
	if e.expired(j, now) {
		return fmt.Errorf("the switchlet proof came after the deadline")
	}
	pid := e.ProcessID()
	r, err := e.observeOwned(j)
	if err != nil || !r.Configuration || !r.Runtime {
		return fmt.Errorf("candidate health not verified")
	}
	// Health reads the main process itself; it must still be the caller.
	if e.ProcessID() != pid {
		return errNotTheSwitchlet
	}
	return e.commit(j, now, started)
}

type peerKey struct{}

// PeerContext adds the process id of a unix socket peer to ctx. The supervisor
// uses it as http.Server.ConnContext.
func PeerContext(ctx context.Context, c net.Conn) context.Context {
	u, ok := c.(*net.UnixConn)
	if !ok {
		return ctx
	}
	raw, err := u.SyscallConn()
	if err != nil {
		return ctx
	}
	var cred *unix.Ucred
	if raw.Control(func(fd uintptr) { cred, err = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED) }) != nil || err != nil || cred.Pid < 1 {
		return ctx
	}
	return context.WithValue(ctx, peerKey{}, fmt.Sprint(cred.Pid))
}

func (e *Engine) serveSwitchlet(w http.ResponseWriter, r *http.Request) {
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4096))
	var report SwitchletReport
	if err != nil || Decode(data, &report) != nil {
		http.Error(w, "invalid request", http.StatusBadRequest)
		return
	}
	pid, _ := r.Context().Value(peerKey{}).(string)
	out, err := e.SwitchletReport(r.Context(), pid, report, time.Now())
	if err != nil {
		http.Error(w, "artifact operation rejected: "+SafeReason(err), http.StatusConflict)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

// ReportSwitchlet sends one report to the supervisor of this switch.
func ReportSwitchlet(ctx context.Context, r SwitchletReport) (*SwitchletUpgrade, error) {
	data, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	raw, err := supervisorPost(ctx, switchletProofPath, data)
	if err != nil {
		return nil, err
	}
	var out SwitchletUpgrade
	if err := Decode(raw, &out); err != nil {
		return nil, err
	}
	return &out, nil
}
