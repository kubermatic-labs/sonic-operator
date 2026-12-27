// SPDX-License-Identifier: Apache-2.0
package artifact

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"slices"
	"time"
)

// Switchlet upgrades that a switchlet requests for its own switch.
//
// On a switch that ZTP installed there is no SwitchArtifact that owns the
// supervisor, and no manager reaches the switch. The running switchlet reads
// the declared release from its own SwitchArtifact, downloads it into the
// content store and asks the supervisor for it here. The supervisor accepts
// that only when ZTP installed it with SwitchletUpgradePolicy, checks the
// digest of the bytes again, takes every option of the unit from the installed
// one, and otherwise treats the release like any other artifact:
// switchlet_upgrade.go says who confirms it.

const (
	// SwitchletUpgradeProtocol names the request. Like the proof protocol it
	// is compiled into every switchlet that can send it, and the supervisor
	// refuses a release without it: that switchlet could never be upgraded
	// again from the cluster.
	SwitchletUpgradeProtocol = "SONIC-SWITCHLET-UPGRADE-V1"
	// SwitchletBaseline is the baseline of a policy written by ZTP. It does
	// not change with the SONiC image: the journal on /host stays readable.
	SwitchletBaseline = "switchlet-ztp"
	// SwitchletReleasesDeclared accepts every release that the switch's
	// SwitchArtifact declares.
	SwitchletReleasesDeclared = "Declared"
	// MaxSwitchletBytes bounds a switchlet binary.
	MaxSwitchletBytes = 96 << 20

	// Where ZTP installs the supervisor, its unit and its policy, and the
	// directory of the supervisor's journal.
	SupervisorFile     = "/" + supervisorPath
	SupervisorUnitFile = "/" + supervisorUnitPath
	PolicyFile         = "/" + bootstrapPolicyPath
	StateDir           = "/host/sonic-operator-artifacts"

	switchletUpgradePath = "/switchlet/upgrade"
	maxAccepted          = 4
)

// SwitchletUpgradePolicy lets the running switchlet request releases.
type SwitchletUpgradePolicy struct {
	// Releases is SwitchletReleasesDeclared.
	Releases string `json:"releases"`
	// Accepted are the SHA-256 digests of the switchlets ZTP installed, the
	// first version an upgrade may fall back to.
	Accepted []string `json:"accepted"`
}

// ProvisionedPolicy is the policy that ZTP installs on a switch with the
// SONiC image whose sonic_version.yml has the digest image, and the switchlet
// with the digest switchlet.
func ProvisionedPolicy(image, switchlet string) ([]byte, error) {
	return json.Marshal(Policy{Baseline: SwitchletBaseline, ImageSHA256: image,
		SwitchletUpgrades: &SwitchletUpgradePolicy{Releases: SwitchletReleasesDeclared, Accepted: []string{switchlet}}})
}

func (p *SwitchletUpgradePolicy) validate() error {
	if p == nil {
		return fmt.Errorf("switchlet upgrades are not enabled on this switch; run ZTP again with the supervisor artifact configured")
	}
	if p.Releases != SwitchletReleasesDeclared || !validAccepted(p.Accepted) || len(p.Accepted) == 0 {
		return fmt.Errorf("invalid switchlet upgrade policy; run ZTP again")
	}
	return nil
}

func validAccepted(hashes []string) bool {
	return len(hashes) <= maxAccepted && !slices.ContainsFunc(hashes, func(h string) bool { return !shaPattern.MatchString(h) })
}

// policyFor is the policy that applies to j: the installed one, and for a
// switchlet that a switchlet requested the binaries j accepted.
func (e *Engine) policyFor(j *journal) Policy {
	p := e.Policy
	if j != nil && j.Provisioned && p.SwitchletUpgrades.validate() == nil {
		p.accepted = append(slices.Clone(p.SwitchletUpgrades.Accepted), j.Accepted...)
	}
	return p
}

// verifyProvisioned checks the supervisor of a switch that ZTP installed.
func (e *Engine) verifyProvisioned() error {
	if err := e.Policy.SwitchletUpgrades.validate(); err != nil {
		return err
	}
	if _, _, err := e.read(bootstrapState[1:] + "/owner.json"); !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("the supervisor of this switch belongs to a SwitchArtifact bootstrap; a switchlet cannot request a release")
	}
	unit, mode, err := e.read(supervisorUnitPath)
	if err != nil || string(unit) != SupervisorUnit || mode != 0644 {
		return fmt.Errorf("the supervisor unit is not the one ZTP installs; run ZTP again")
	}
	for p, want := range map[string]fs.FileMode{supervisorPath: 0755, bootstrapPolicyPath: 0600} {
		if err := e.safe(p); err != nil {
			return err
		}
		info, err := e.root.Lstat(p)
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != want {
			return fmt.Errorf("the supervisor files are not the ones ZTP installs; run ZTP again")
		}
	}
	return nil
}

// supersedable reports whether b may follow old. A settled release of
// another SwitchArtifact, for example a deleted one, is history: a switch has
// one SwitchArtifact, and its switchlet reads no other.
func (old *journal) supersedable(b Bundle) error {
	if old.Provisioned != b.Provisioned {
		return fmt.Errorf("artifact ownership conflict")
	}
	if !b.Provisioned {
		return nil
	}
	if !old.settled() && (old.Owner != b.Owner || old.Generation != b.Generation) {
		return fmt.Errorf("another switchlet release is in flight")
	}
	return nil
}

func (j *journal) settled() bool {
	return j.Phase == "Confirmed" || j.Phase == "RolledBack" || j.Phase == "Conflict"
}

// acceptRelease records the binaries that an upgrade requested by a switchlet
// may install and restore: the declared one, the running one if it was
// installed by ZTP or confirmed, and the last confirmed one.
func (e *Engine) acceptRelease(j *journal, plans []stagedPlan) error {
	if !j.Provisioned {
		return nil
	}
	known := slices.Clone(e.Policy.SwitchletUpgrades.Accepted)
	var active []string
	if j.Active != nil {
		for _, f := range j.Active.Files {
			if f.Slot == "AgentBinary" {
				active = append(active, f.Hash)
			}
		}
	}
	known = append(known, active...)
	for _, p := range plans {
		if p.file.Slot != "AgentBinary" {
			continue
		}
		if !slices.Contains(known, Digest(p.previous)) {
			return fmt.Errorf("the installed switchlet was neither installed by ZTP nor confirmed by an upgrade; run ZTP again")
		}
		j.Accepted = append([]string{p.file.SHA256, Digest(p.previous)}, active...)
	}
	return nil
}

// SwitchletRequest asks the supervisor for a release, or, without an Owner,
// for the state of the last one.
type SwitchletRequest struct {
	Protocol string `json:"protocol"`
	// Owner is the UID of the SwitchArtifact.
	Owner      string `json:"owner,omitempty"`
	Target     string `json:"target,omitempty"`
	Generation int64  `json:"generation,omitempty"`
	SHA256     string `json:"sha256,omitempty"`
}

// SwitchletState is the last release of the supervisor's journal.
type SwitchletState struct {
	// Enabled says that the policy lets a switchlet request releases.
	Enabled    bool   `json:"enabled"`
	Owner      string `json:"owner,omitempty"`
	Generation int64  `json:"generation,omitempty"`
	SHA256     string `json:"sha256,omitempty"`
	Phase      string `json:"phase,omitempty"`
	Reason     string `json:"reason,omitempty"`
	Attempt    int    `json:"attempt,omitempty"`
	// Settled says that nothing is in flight.
	Settled bool `json:"settled"`
	// Final says that this generation is confirmed or not installed again.
	Final bool `json:"final,omitempty"`
}

func (e *Engine) switchletState(j *journal) *SwitchletState {
	s := &SwitchletState{Enabled: e.Policy.SwitchletUpgrades.validate() == nil, Settled: true}
	if j == nil {
		return s
	}
	s.Phase, s.Reason, s.Settled = j.Phase, j.Reason, j.settled()
	if !j.Provisioned {
		return s
	}
	s.Owner, s.Generation, s.Attempt = j.Owner, j.Generation, j.Attempt
	for _, f := range j.Files {
		if f.Slot == "AgentBinary" {
			s.SHA256 = f.Hash
		}
	}
	s.Final = j.Phase == "Confirmed" || j.Phase == "Conflict" || (j.Phase == "RolledBack" && (!j.Unproven || j.Attempt >= maxSwitchletAttempts))
	return s
}

// SwitchletRequest handles one request of the process pid.
func (e *Engine) SwitchletRequest(ctx context.Context, pid string, r SwitchletRequest, now time.Time) (*SwitchletState, error) {
	if r.Protocol != SwitchletUpgradeProtocol {
		return nil, fmt.Errorf("unsupported switchlet upgrade protocol")
	}
	if e.ProcessID == nil || pid == "" || pid != e.ProcessID() {
		return nil, errNotTheSwitchlet
	}
	if r.Owner != "" {
		b, err := e.switchletBundle(ctx, r)
		if err != nil {
			return nil, err
		}
		if _, err := e.EnsureContext(ctx, b, now); err != nil {
			return nil, err
		}
	}
	if err := e.mu.LockContext(ctx); err != nil {
		return nil, err
	}
	defer e.mu.Unlock()
	j, err := e.load()
	if err != nil {
		return nil, err
	}
	return e.switchletState(j), nil
}

// switchletBundle builds the bundle of r from the content store and the
// installed unit: a request chooses nothing but the binary.
func (e *Engine) switchletBundle(ctx context.Context, r SwitchletRequest) (Bundle, error) {
	var b Bundle
	if err := e.Policy.SwitchletUpgrades.validate(); err != nil {
		return b, err
	}
	if !shaPattern.MatchString(r.SHA256) {
		return b, fmt.Errorf("invalid switchlet digest")
	}
	unit, _, err := e.read(agentUnitPath)
	if err != nil {
		return b, fmt.Errorf("installed agent unit unreadable")
	}
	options, err := releaseSwitchletOptions(unit)
	if err != nil {
		return b, err
	}
	data, err := readContent(ctx, e.root.Name(), r.SHA256)
	if err != nil {
		return b, err
	}
	if !bytes.Contains(data, []byte(SwitchletUpgradeProtocol)) {
		return b, fmt.Errorf("the declared switchlet cannot request upgrades itself; it is older than this feature and could not be replaced from the cluster again")
	}
	return Bundle{Provisioned: true, Owner: r.Owner, Target: r.Target, Generation: r.Generation, Baseline: e.Policy.Baseline, Agent: &options,
		Files: []File{{Slot: "AgentBinary", SHA256: r.SHA256, Data: data}}}, nil
}

func readContent(ctx context.Context, root, digest string) ([]byte, error) {
	store, err := openContent(root)
	if err != nil {
		return nil, fmt.Errorf("content store unavailable")
	}
	defer store.Close()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	data, _, err := store.read(path.Join(store.state, "blobs", digest))
	if err != nil || Digest(data) != digest {
		return nil, fmt.Errorf("verified content unavailable")
	}
	return data, nil
}

// ErrDigestMismatch says that downloaded bytes are not the declared ones.
var ErrDigestMismatch = errors.New("the downloaded file does not have the declared SHA-256 digest; it was deleted and not run")

// StoreContent puts the file with the SHA-256 digest into the content store
// of the switch, where the supervisor reads it, and drops every other file
// there. fetch writes the file, and is not called when the store has it. The
// bytes get the name the supervisor reads only after their digest was right.
func StoreContent(ctx context.Context, root, digest string, fetch func(context.Context, io.Writer) error) error {
	if !shaPattern.MatchString(digest) {
		return fmt.Errorf("invalid content digest")
	}
	store, err := openContent(root)
	if err != nil {
		return fmt.Errorf("content store unavailable: %w", err)
	}
	defer store.Close()
	for _, dir := range []string{"blobs", "partial"} {
		if err := store.mkdirDurable(path.Join(store.state, dir)); err != nil {
			return err
		}
	}
	blob := path.Join(store.state, "blobs", digest)
	if data, _, err := store.read(blob); err == nil && Digest(data) == digest {
		return nil
	}
	if err := store.dropContent(); err != nil {
		return err
	}
	free, err := store.available(store.state)
	if err != nil || free < MaxSwitchletBytes+RecoveryReserveBytes {
		return fmt.Errorf("not enough free space on /host for a switchlet and the recovery reserve")
	}
	partial := path.Join(store.state, "partial", digest)
	f, err := store.root.OpenFile(partial, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	kept := false
	defer func() {
		if !kept {
			_ = store.root.Remove(partial)
		}
	}()
	sum := sha256.New()
	limit := &limitedWriter{w: io.MultiWriter(f, sum), left: MaxSwitchletBytes}
	err = fetch(ctx, limit)
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	if hex.EncodeToString(sum.Sum(nil)) != digest {
		return ErrDigestMismatch
	}
	if err := store.root.Rename(partial, blob); err != nil {
		return err
	}
	kept = true
	return errors.Join(store.syncDir(path.Dir(blob)), store.syncDir(path.Dir(partial)))
}

// dropContent empties the content store.
func (e *Engine) dropContent() error {
	for _, folder := range []string{"blobs", "partial"} {
		dir, err := e.root.Open(path.Join(e.state, folder))
		if err != nil {
			return err
		}
		entries, err := dir.ReadDir(-1)
		_ = dir.Close()
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if entry.IsDir() || !shaPattern.MatchString(entry.Name()) {
				return fmt.Errorf("unknown entry in the content store")
			}
			if err := e.root.Remove(path.Join(e.state, folder, entry.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

type limitedWriter struct {
	w    io.Writer
	left int64
}

func (l *limitedWriter) Write(p []byte) (int, error) {
	if int64(len(p)) > l.left {
		return 0, fmt.Errorf("the file is larger than %d MiB", MaxSwitchletBytes>>20)
	}
	l.left -= int64(len(p))
	return l.w.Write(p)
}

func (e *Engine) serveSwitchletRequest(w http.ResponseWriter, r *http.Request) {
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4096))
	var request SwitchletRequest
	if err != nil || Decode(data, &request) != nil {
		http.Error(w, "invalid request", http.StatusBadRequest)
		return
	}
	pid, _ := r.Context().Value(peerKey{}).(string)
	out, err := e.SwitchletRequest(r.Context(), pid, request, time.Now())
	if err != nil {
		http.Error(w, "artifact operation rejected: "+SafeReason(err), http.StatusConflict)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

// RequestSwitchlet sends one request to the supervisor of this switch. The
// answer may carry fields of a newer supervisor.
func RequestSwitchlet(ctx context.Context, r SwitchletRequest) (*SwitchletState, error) {
	r.Protocol = SwitchletUpgradeProtocol
	data, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	raw, err := supervisorPost(ctx, switchletUpgradePath, data)
	if err != nil {
		return nil, err
	}
	var out SwitchletState
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("invalid supervisor response")
	}
	return &out, nil
}
