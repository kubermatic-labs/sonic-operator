// SPDX-License-Identifier: Apache-2.0
package artifact

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
)

// The running switchlet requests a declared version of the rollback watchdog as
// it requests its own (switchlet_request.go): it puts the file into the content
// store, and asks the supervisor. The request has a path of its own. A
// supervisor that cannot upgrade the watchdog refuses it, and the switchlet then
// does not report the capability.

const (
	// WatchdogUpgradeProtocol names the request.
	WatchdogUpgradeProtocol = "SONIC-WATCHDOG-UPGRADE-V1"

	// WatchdogOtherImage is the reason of an upgrade that only another SONiC
	// image can end, because something may be installed there; Detail names it. It
	// is in no journal.
	WatchdogOtherImage = "OtherImage"

	// WatchdogJournalFile is the journal of the upgrade. The ZTP script reads the
	// fields "phase", "reason", "released", "image", "imageName" and "kept".
	WatchdogJournalFile = StateDir + "/" + watchdogDir + "/journal.json"

	watchdogUpgradePath = "/watchdog/upgrade"
)

// WatchdogRequest asks the supervisor for a version of the watchdog, or, without
// an Owner, for the state of the last upgrade.
type WatchdogRequest struct {
	Protocol string `json:"protocol"`
	// Owner is the UID of the SwitchArtifact.
	Owner      string `json:"owner,omitempty"`
	Target     string `json:"target,omitempty"`
	Generation int64  `json:"generation,omitempty"`
	SHA256     string `json:"sha256,omitempty"`
}

// WatchdogState is the last upgrade in the supervisor's journal.
type WatchdogState struct {
	// Enabled says that this supervisor accepts a version of the watchdog.
	Enabled bool `json:"enabled"`
	// Installed is the digest of the installed watchdog; empty if it cannot be
	// read.
	Installed  string `json:"installed,omitempty"`
	Owner      string `json:"owner,omitempty"`
	Generation int64  `json:"generation,omitempty"`
	SHA256     string `json:"sha256,omitempty"`
	Phase      string `json:"phase,omitempty"`
	Reason     string `json:"reason,omitempty"`
	Detail     string `json:"detail,omitempty"`
	// Settled says that nothing is in flight and transactions may start.
	Settled bool `json:"settled"`
	// Final says that this generation is confirmed, and still installed, or not
	// installed (again).
	Final bool `json:"final,omitempty"`
}

func (e *Engine) watchdogStatus() (*WatchdogState, error) {
	j, err := e.loadWatchdog()
	if err != nil {
		return nil, err
	}
	s := &WatchdogState{Enabled: e.Watchdog != nil && e.Policy.SwitchletUpgrades.validate() == nil, Settled: true}
	if data, _, err := e.read(watchdogPath); err == nil {
		s.Installed = Digest(data)
	}
	if j != nil {
		s.Owner, s.Generation, s.SHA256 = j.Owner, j.Generation, j.SHA256
		s.Phase, s.Reason, s.Detail = j.Phase, j.Reason, j.Detail
		s.Settled, s.Final = j.Released, j.Released && j.final() && !j.lost(s.Installed)
		if err := e.otherImage(j); err != nil {
			s.Reason, s.Detail = WatchdogOtherImage, err.Error()
		}
	}
	return s, nil
}

// WatchdogRequest handles one request of the process pid.
func (e *Engine) WatchdogRequest(ctx context.Context, pid string, r WatchdogRequest) (*WatchdogState, error) {
	if r.Protocol != WatchdogUpgradeProtocol {
		return nil, fmt.Errorf("unsupported watchdog upgrade protocol")
	}
	if e.ProcessID == nil || pid == "" || pid != e.ProcessID() {
		return nil, errNotTheSwitchlet
	}
	if r.Owner != "" {
		if err := e.Policy.SwitchletUpgrades.validate(); err != nil {
			return nil, err
		}
		if err := e.StageWatchdog(ctx, WatchdogRelease{Owner: r.Owner, Target: r.Target, Generation: r.Generation, SHA256: r.SHA256}); err != nil {
			return nil, err
		}
	}
	if err := e.mu.LockContext(ctx); err != nil {
		return nil, err
	}
	defer e.mu.Unlock()
	return e.watchdogStatus()
}

func (e *Engine) serveWatchdogRequest(w http.ResponseWriter, r *http.Request) {
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4096))
	var request WatchdogRequest
	if err != nil || Decode(data, &request) != nil {
		http.Error(w, "invalid request", http.StatusBadRequest)
		return
	}
	pid, _ := r.Context().Value(peerKey{}).(string)
	out, err := e.WatchdogRequest(r.Context(), pid, request)
	if err != nil {
		http.Error(w, "artifact operation rejected: "+SafeReason(err), http.StatusConflict)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

// RequestWatchdog sends one request to the supervisor of this switch. The answer
// may carry fields of a newer supervisor. A supervisor that cannot upgrade the
// watchdog answers ErrUnsupportedRequest.
func RequestWatchdog(ctx context.Context, r WatchdogRequest) (*WatchdogState, error) {
	r.Protocol = WatchdogUpgradeProtocol
	data, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	raw, err := supervisorPost(ctx, watchdogUpgradePath, data)
	if err != nil {
		return nil, err
	}
	var out WatchdogState
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("invalid supervisor response")
	}
	return &out, nil
}
