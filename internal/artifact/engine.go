// SPDX-License-Identifier: Apache-2.0
package artifact

import (
	"bytes"
	"context"
	"crypto/rand"
	"debug/elf"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"
	"syscall"
	"time"

	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/artifactstate"

	"golang.org/x/sys/unix"
)

// Policy is installed locally with the supervisor by ZTP, not accepted over its
// socket.
type Policy struct {
	Baseline    string `json:"baseline"`
	ImageSHA256 string `json:"imageSHA256,omitempty"`
	// SwitchletUpgrades lets the switchlet request releases for itself; see
	// switchlet_request.go.
	SwitchletUpgrades *SwitchletUpgradePolicy `json:"switchletUpgrades,omitempty"`
}
type savedFile struct {
	ObservedHash    string      `json:"observedHash,omitempty"`
	ObservedMode    fs.FileMode `json:"observedMode,omitempty"`
	ObservedExisted bool        `json:"observedExisted"`
	Slot            string      `json:"slot"`
	Path            string      `json:"path"`
	Hash            string      `json:"hash"`
	Mode            fs.FileMode `json:"mode"`
	PreviousHash    string      `json:"previousHash,omitempty"`
	PreviousMode    fs.FileMode `json:"previousMode,omitempty"`
	Existed         bool        `json:"existed"`
}

// journal intentionally has no Bundle, Data, PEM, source reference or error field.
//
// An older supervisor reads it after a rollback and refuses fields it does not
// know, so a new field must stay absent until it is needed, and no field that is
// written today may go. testdata/switchlet-journals.jsonl pins the format.
type journal struct {
	// PackagesPrepared is always false: earlier supervisors wrote it for the
	// platform packages they could install.
	PackagesPrepared      bool          `json:"packagesPrepared"`
	BootPriorPhase        string        `json:"bootPriorPhase,omitempty"`
	Version               int           `json:"version"`
	Reserved              bool          `json:"reserved,omitempty"`
	DependencyActivated   bool          `json:"dependencyActivated,omitempty"`
	Reason                string        `json:"reason,omitempty"`
	RuntimeSwitchletDrift bool          `json:"runtimeSwitchletDrift,omitempty"`
	DeadlineUptime        int64         `json:"deadlineUptime,omitempty"`
	ActivationBootID      string        `json:"activationBootID,omitempty"`
	RollbackPID           string        `json:"rollbackPID,omitempty"`
	Active                *bootManifest `json:"active,omitempty"`
	RollbackActivated     bool          `json:"rollbackActivated,omitempty"`
	PreviousPID           string        `json:"previousPID,omitempty"`
	BootID                string        `json:"bootID,omitempty"`
	Owner                 string        `json:"owner"`
	Target                string        `json:"target"`
	Baseline              string        `json:"baseline"`
	Generation            int64         `json:"generation"`
	Identity              string        `json:"identity"`
	Token                 string        `json:"token"`
	Phase                 string        `json:"phase"`
	Deadline              time.Time     `json:"deadline"`
	Changed               bool          `json:"changed"`
	Files                 []savedFile   `json:"files"`
	// Switchlet marks an upgrade that only the candidate itself confirms;
	// see switchlet_upgrade.go for this and the three fields below. It is always
	// set: load refuses any other journal.
	Switchlet bool `json:"switchlet,omitempty"`
	// Attempt counts the installations of the same candidate.
	Attempt int `json:"attempt,omitempty"`
	// Unproven marks a rollback that does not condemn the candidate.
	Unproven bool `json:"unproven,omitempty"`
	// RestoredReached says that kube-apiserver was reached again after it.
	RestoredReached bool `json:"restoredReached,omitempty"`
	// Provisioned marks a release that the switchlet of a switch installed
	// by ZTP requested, and is always set too; Accepted are the binaries it may
	// install and restore.
	Provisioned bool     `json:"provisioned,omitempty"`
	Accepted    []string `json:"accepted,omitempty"`
}
type bootManifest struct {
	Token  string      `json:"token"`
	Files  []savedFile `json:"files"`
	BootID string      `json:"bootID,omitempty"`
}
type Engine struct {
	AvailableSpace            func(string) (uint64, error)
	BootRuntimeRestore        func() error
	SwitchletRecoveryGuard    func(context.Context, string, string, string, func() error) error
	ActivateSwitchletRecovery func() error
	SwitchletRecoveryHealth   func() error
	MutationGuard             func(context.Context, func() error) error
	PauseRuntime              bool
	Finalize                  func() error
	DeferActivation           bool
	mu                        requestMutex
	requestContext            context.Context
	root                      *os.Root
	state                     string
	lock                      *os.File
	Policy                    Policy
	Health                    func() error
	Activate                  func() error
	BootID                    func() string
	Preflight                 func(Bundle) error
	ProcessID                 func() string
	Uptime                    func() time.Duration
	// Watchdog is what an upgrade of the rollback watchdog needs from the
	// switch; without it there is none.
	Watchdog WatchdogHost
	// Logf reports the steps of that upgrade.
	Logf func(format string, args ...any)
	// onWrite is called before and after every file replacement. Tests crash
	// the supervisor there.
	onWrite func(path string)
}

func Open(root, state string, policy Policy, health, activate func() error) (*Engine, error) {
	return openStore(root, state, policy, health, activate, true)
}

func openStore(root, state string, policy Policy, health, activate func() error, prune bool) (*Engine, error) {
	if policy.Baseline == "" || health == nil || activate == nil || !path.IsAbs(state) || path.Clean(state) != state {
		return nil, fmt.Errorf("invalid supervisor configuration")
	}
	r, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	e := &Engine{root: r, state: strings.TrimPrefix(state, "/"), Policy: policy, Health: health, Activate: activate}
	if err := e.safe(e.state); err != nil {
		_ = r.Close()
		return nil, err
	}
	if err := e.mkdirDurable(e.state); err != nil {
		_ = r.Close()
		return nil, err
	}
	info, err := r.Stat(e.state)
	if err != nil || info.Mode().Perm() != 0700 {
		_ = r.Close()
		return nil, fmt.Errorf("private supervisor state required")
	}
	if err := e.safe(path.Join(e.state, ".lock")); err != nil {
		_ = r.Close()
		return nil, err
	}
	l, err := r.OpenFile(path.Join(e.state, ".lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		_ = r.Close()
		return nil, err
	}
	if err := unix.Flock(int(l.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = l.Close()
		_ = r.Close()
		return nil, fmt.Errorf("supervisor already running")
	}
	e.lock = l
	if prune {
		if err := e.pruneAbandoned(); err != nil {
			e.Close()
			return nil, err
		}
	}
	return e, nil
}
func (e *Engine) Close() {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.lock != nil {
		_ = e.lock.Close()
		e.lock = nil
	}
	if e.root != nil {
		_ = e.root.Close()
	}
}

// OpenRoot confines resolution even if a path changes; additionally refuse all
// symlinks rather than silently adopting their targets. Parent directories must
// not be writable by unprivileged users.
func (e *Engine) safe(p string) error {
	if p == "" || path.IsAbs(p) || path.Clean(p) != p || p == ".." || strings.HasPrefix(p, "../") {
		return fmt.Errorf("unsafe artifact path")
	}
	parts := strings.Split(p, "/")
	for i := range parts {
		info, err := e.root.Lstat(strings.Join(parts[:i+1], "/"))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("artifact path inspection failed")
		}
		if info.Mode()&fs.ModeSymlink != 0 || info.Mode().Perm()&0022 != 0 {
			return fmt.Errorf("artifact path is symlink or untrusted writable")
		}
		if stat, ok := info.Sys().(*syscall.Stat_t); !ok || stat.Uid != uint32(os.Geteuid()) {
			return fmt.Errorf("artifact path has an untrusted owner")
		}
		if i < len(parts)-1 && !info.IsDir() {
			return fmt.Errorf("artifact parent is not a directory")
		}
	}
	return nil
}
func (e *Engine) read(p string) ([]byte, fs.FileMode, error) {
	if err := e.safe(p); err != nil {
		return nil, 0, err
	}
	f, err := e.root.Open(p)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > MaxBundleBytes {
		return nil, 0, fmt.Errorf("invalid artifact file")
	}
	b, err := io.ReadAll(io.LimitReader(f, MaxBundleBytes+1))
	return b, info.Mode().Perm(), err
}
func (e *Engine) atomic(p string, b []byte, mode fs.FileMode) error {
	if e.requestContext != nil {
		if err := e.requestContext.Err(); err != nil {
			return err
		}
	}
	if err := e.safe(p); err != nil {
		return err
	}
	if e.onWrite != nil {
		e.onWrite(p)
		defer e.onWrite(p)
	}
	dir := path.Dir(p)
	if err := e.mkdirDurable(dir); err != nil {
		return err
	}
	token := make([]byte, 12)
	if _, err := rand.Read(token); err != nil {
		return err
	}
	tmp := path.Join(dir, ".artifact-"+hex.EncodeToString(token))
	f, err := e.root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	defer func() { _ = e.root.Remove(tmp) }()
	_, err = f.Write(b)
	if err == nil {
		err = f.Chmod(mode)
	}
	if err == nil {
		err = f.Sync()
	}
	err = errors.Join(err, f.Close())
	if err != nil {
		return err
	}
	if err := e.root.Rename(tmp, p); err != nil {
		return err
	}
	d, err := e.root.Open(dir)
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()
	return d.Sync()
}

func (e *Engine) syncDir(p string) error {
	d, err := e.root.Open(p)
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()
	return d.Sync()
}
func (e *Engine) mkdirDurable(p string) error {
	parts := strings.Split(p, "/")
	for i := range parts {
		dir := strings.Join(parts[:i+1], "/")
		err := e.root.Mkdir(dir, 0700)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		if err != nil {
			return err
		}
		if err := e.syncDir(path.Dir(dir)); err != nil {
			return err
		}
	}
	return nil
}
func (e *Engine) load() (*journal, error) {
	b, _, err := e.read(path.Join(e.state, "journal.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	j := &journal{}
	if Decode(b, j) != nil || j.Version != 1 || j.Owner == "" || len(j.Token) != 32 || j.Baseline != e.Policy.Baseline || !validPhase(j.Phase) || !validReason(j.Reason) || !validAccepted(j.Accepted) {
		return nil, fmt.Errorf("invalid or incompatible recovery journal")
	}
	if _, err := hex.DecodeString(j.Token); err != nil {
		return nil, fmt.Errorf("invalid recovery token")
	}
	if !j.Switchlet || !j.Provisioned {
		return nil, fmt.Errorf("the recovery journal belongs to a switchlet or a file that this supervisor does not install; reinstall SONiC through ONIE")
	}
	if err := validateManifest(j.Files); err != nil {
		return nil, err
	}
	if j.Active != nil {
		if len(j.Active.Token) != 32 {
			return nil, fmt.Errorf("invalid active recovery token")
		}
		if _, err := hex.DecodeString(j.Active.Token); err != nil {
			return nil, fmt.Errorf("invalid active recovery token")
		}
		if err := validateManifest(j.Active.Files); err != nil {
			return nil, err
		}
	}
	return j, nil
}

// validateManifest accepts exactly the two files of a switchlet release.
func validateManifest(files []savedFile) error {
	if len(files) != 2 {
		return fmt.Errorf("invalid recovery manifest size")
	}
	seen := map[string]bool{}
	for _, f := range files {
		p, mode, err := destination(f.Slot)
		if err != nil || p != f.Path || !shaPattern.MatchString(f.Hash) || f.Mode != mode || seen[p] || (f.Existed && (!shaPattern.MatchString(f.PreviousHash) || f.PreviousMode&^0777 != 0)) {
			return fmt.Errorf("recovery destination changed")
		}
		seen[p] = true
	}
	return nil
}
func (e *Engine) save(j *journal) error {
	if j.Version == 0 {
		j.Version = 1
	}
	b, err := json.Marshal(j)
	if err != nil {
		return err
	}
	return e.atomic(path.Join(e.state, "journal.json"), b, 0600)
}
func (e *Engine) storage(j *journal, which string, i int) string {
	return path.Join(e.state, j.Token, which, fmt.Sprint(i))
}

func (e *Engine) Ensure(b Bundle, now time.Time) (result *Result, retErr error) {
	return e.ensure(context.Background(), b, now)
}
func (e *Engine) EnsureContext(ctx context.Context, b Bundle, now time.Time) (*Result, error) {
	return e.ensure(ctx, b, now)
}

//nolint:gocyclo // Existing safety-check sequence; split only with dedicated tests.
func (e *Engine) ensure(ctx context.Context, b Bundle, now time.Time) (result *Result, retErr error) {
	if err := e.mu.LockContext(ctx); err != nil {
		return nil, err
	}
	defer e.mu.Unlock()
	defer e.bindRequest(ctx)()
	if err := b.Validate(); err != nil {
		return nil, err
	}
	if err := e.watchdogBusy(); err != nil {
		return nil, err
	}
	if e.Preflight != nil {
		if err := e.Preflight(b); err != nil {
			return nil, err
		}
	}
	if b.Baseline != e.Policy.Baseline {
		return nil, fmt.Errorf("installed baseline mismatch")
	}
	old, err := e.load()
	if err != nil {
		return nil, err
	}
	if err := e.pruneAbandoned(); err != nil {
		return nil, err
	}
	defer func() {
		if retErr != nil {
			_ = e.pruneAbandoned()
		}
	}()
	if old != nil {
		if err := old.supersedable(b); err != nil {
			return nil, err
		}
	}
	if old != nil && !(old.settled() && old.Owner != b.Owner) {
		if old.Owner != b.Owner || old.Target != b.Target || old.Generation > b.Generation {
			return nil, fmt.Errorf("artifact ownership conflict")
		}
		if old.Generation == b.Generation && old.Identity != b.Identity() {
			return nil, fmt.Errorf("artifact identity changed without a new generation")
		}
		if !old.settled() {
			if old.Identity != b.Identity() {
				return nil, fmt.Errorf("artifact recovery pending")
			}
			return e.observe(b, old)
		}
		if old.Phase == "RolledBack" && old.Identity == b.Identity() {
			if err := old.restageable(); err != nil {
				return nil, err
			}
		}
		r, err := e.observe(b, old)
		if err == nil && r.Configuration && r.Runtime && r.Persistence && old.Identity == b.Identity() {
			return r, nil
		}
	}
	unit, err := SwitchletUnit(*b.Unit)
	if err != nil {
		return nil, err
	}
	files := append(append([]File(nil), b.Files...), File{Slot: slotUnit, SHA256: Digest(unit), Data: unit})
	if err := validateCandidates(files); err != nil {
		return nil, err
	}
	token, err := newToken()
	if err != nil {
		return nil, err
	}
	j := &journal{Version: 1, Owner: b.Owner, Target: b.Target, Baseline: b.Baseline, Generation: b.Generation, Identity: b.Identity(), Token: token, Phase: "Staged", Deadline: now.Add(5 * time.Minute), Provisioned: b.Provisioned}
	if err := e.armDeadline(j, now); err != nil {
		return nil, err
	}
	if old != nil {
		j.Active = old.Active
	}
	if e.BootID != nil {
		j.BootID = e.BootID()
	}
	if e.ProcessID != nil {
		j.PreviousPID = e.ProcessID()
	}
	plans := make([]stagedPlan, 0, len(files))
	for _, f := range files {
		p, m, err := destination(f.Slot)
		if err != nil {
			return nil, err
		}
		previous, mode, err := e.read(p)
		exists := err == nil
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		sf := savedFile{Slot: f.Slot, Path: p, Hash: f.SHA256, Mode: m, Existed: exists, PreviousMode: mode, ObservedExisted: exists, ObservedMode: mode}
		if exists {
			sf.ObservedHash = Digest(previous)
		}
		// Keep last confirmed bytes as rollback material even when the current
		// file has drifted. CAS still binds to the actual pre-stage observation.
		if j.Active != nil {
			for index, activeFile := range j.Active.Files {
				if activeFile.Slot != f.Slot {
					continue
				}
				active := *j
				active.Token = j.Active.Token
				working, _, err := e.read(e.storage(&active, "new", index))
				if err != nil || Digest(working) != activeFile.Hash {
					return nil, fmt.Errorf("last confirmed recovery content unavailable")
				}
				previous = working
				sf.Existed = true
				sf.PreviousMode = activeFile.Mode
				break
			}
		}
		if sf.Existed {
			sf.PreviousHash = Digest(previous)
		}
		plans = append(plans, stagedPlan{file: f, record: sf, previous: previous})
		j.Files = append(j.Files, sf)
	}
	if err := e.acceptRelease(j, plans); err != nil {
		return nil, err
	}
	if err := validateSwitchletPlans(e.accepted(j), plans); err != nil {
		return nil, err
	}
	if err := e.stageSwitchlet(j, old, b); err != nil {
		return nil, err
	}
	if err := e.stagingSpace(plans); err != nil {
		return nil, err
	}
	for i, p := range plans {
		if p.record.Existed {
			if err := e.atomic(e.storage(j, "old", i), p.previous, 0600); err != nil {
				return nil, err
			}
		}
		if err := e.atomic(e.storage(j, "new", i), p.file.Data, 0600); err != nil {
			return nil, err
		}
	}
	if err := e.save(j); err != nil {
		return nil, err
	}
	if err := e.pruneContent(j); err != nil {
		return nil, err
	}
	return &Result{Phase: j.Phase, Token: j.Token, Identity: j.Identity}, nil
}

// newToken returns a random identity for an upgrade.
func newToken() (string, error) {
	token := make([]byte, 16)
	if _, err := rand.Read(token); err != nil {
		return "", err
	}
	return hex.EncodeToString(token), nil
}

func validateCandidates(files []File) error {
	for _, f := range files {
		if f.Slot != slotBinary {
			continue
		}
		if err := validateExecutable("switchlet", f.Data); err != nil {
			return err
		}
	}
	return nil
}

func validateExecutable(what string, data []byte) error {
	binary, err := elf.NewFile(bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("%s candidate is not a valid ELF executable", what)
	}
	valid := (binary.Type == elf.ET_EXEC || binary.Type == elf.ET_DYN) && binary.Machine == elf.EM_X86_64 && binary.Class == elf.ELFCLASS64 && len(binary.Progs) > 0
	_ = binary.Close()
	if !valid {
		return fmt.Errorf("%s candidate does not match supported x86-64 baseline", what)
	}
	return nil
}

// ErrActivationPending says that a step waits until the supervisor is ready.
var ErrActivationPending = errors.New("activation waits for the supervisor to be ready")

// Tick is invoked only by the external supervisor, never by the switchlet process.
// A partially installed transaction is rolled back after any supervisor crash.
func (e *Engine) Tick(now time.Time) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if e.MutationGuard != nil {
		entered := false
		err := e.MutationGuard(ctx, func() error { entered = true; return e.tick(ctx, now) })
		if err != nil && !entered && errors.Is(err, artifactstate.ErrForeignPending) {
			return errors.Join(err, e.restoreSwitchletDependencyContext(ctx, now))
		}
		return err
	}
	return e.tick(ctx, now)
}

//nolint:gocyclo // Existing safety-check sequence; split only with dedicated tests.
func (e *Engine) tick(ctx context.Context, now time.Time) error {
	if err := e.mu.LockContext(ctx); err != nil {
		return err
	}
	defer e.mu.Unlock()
	j, err := e.load()
	if err != nil || j == nil {
		return err
	}
	if j.Phase == "RestoringBoot" || ((j.Phase == "WaitingForeign" || j.Phase == "RestoringSwitchlet") && j.BootPriorPhase != "") {
		return e.restoreBootLocked()
	}
	if j.Phase == "ActivatingBoot" || j.Phase == "RecoveringBoot" {
		if e.BootID != nil && j.BootID != e.BootID() {
			return e.restoreBootLocked()
		}
		if j.Phase == "ActivatingBoot" && e.expired(j, now) {
			j.Phase = "RecoveringBoot"
			j.Reason = "BootRecovery"
			if err := e.save(j); err != nil {
				return err
			}
		}
		if e.PauseRuntime {
			return nil
		}
		if e.BootRuntimeRestore != nil {
			if err := e.BootRuntimeRestore(); err != nil {
				return err
			}
		}
		j, err = e.load()
		if err != nil {
			return err
		}
		j.Active.BootID = e.BootID()
		j.Phase = j.BootPriorPhase
		j.BootPriorPhase = ""
		if err := e.save(j); err != nil {
			return err
		}
		return e.release(j)
	}
	if j.Phase == "Confirmed" || j.Phase == "RolledBack" {
		return e.release(j)
	}
	if !j.Reserved {
		r, err := artifactstate.Read(e.reservationDir())
		if err != nil {
			return err
		}
		if r != nil && r.Phase != "Idle" {
			if r.Token != j.Token || r.Manifest != j.Identity {
				return fmt.Errorf("reservation/journal identity mismatch")
			}
			j.Reserved = true
			j.Phase = "RolledBack"
			if err := e.save(j); err != nil {
				return err
			}
			return e.release(j)
		}
	}
	if j.Phase == "Staged" && e.expired(j, now) {
		j.abandonStaged()
		return e.save(j)
	}
	if j.Phase == "Installing" || j.Phase == "RollingBack" || j.Phase == "RestoringSwitchlet" || j.Phase == "WaitingForeign" || ((j.Phase == "AwaitingConfirmation" || j.Phase == "Activating") && e.expired(j, now)) {
		e.judgeSwitchlet(j)
		return e.rollback(j)
	}
	if j.Phase == "Activating" {
		if e.PauseRuntime {
			return nil
		}
		if err := e.Activate(); err != nil {
			if latest, loadErr := e.load(); loadErr == nil && latest != nil && latest.Token == j.Token {
				j = latest
			} else {
				return errors.Join(err, loadErr)
			}
			j.Reason = "CandidateActivation"
			return e.rollback(j)
		}
		j, err = e.load()
		if err != nil {
			return err
		}
		j.Phase = "AwaitingConfirmation"
		return e.save(j)
	}
	if j.Phase != "Staged" {
		return nil
	}
	if err := e.validateProtectedSwitchlet(j, "new", j.Files); err != nil {
		return err
	}
	if err := e.validateProtectedSwitchlet(j, "old", j.Files); err != nil {
		return err
	}
	// Check every old value before the first mutation; a conflict belongs to
	// the local writer and must not be overwritten by rollback.
	for _, f := range j.Files {
		old, mode, err := e.read(f.Path)
		if (f.ObservedExisted && (err != nil || Digest(old) != f.ObservedHash || mode != f.ObservedMode)) || (!f.ObservedExisted && !errors.Is(err, fs.ErrNotExist)) {
			j.Phase = "Conflict"
			j.Reason = "SourceConflict"
			if err := e.save(j); err != nil {
				return err
			}
			return fmt.Errorf("artifact staging compare-and-swap conflict")
		}
	}
	// The time for the proof does not include the wait for other writers.
	if err := e.armDeadline(j, now); err != nil {
		return err
	}
	// Nor may a process that was started during the wait give it.
	if e.ProcessID != nil {
		j.PreviousPID = e.ProcessID()
	}
	if err := e.reserve(j); err != nil {
		return err
	}
	j.Phase = "Installing"
	if err := e.save(j); err != nil {
		return err
	}
	for i, f := range j.Files {
		data, _, err := e.read(e.storage(j, "new", i))
		if err != nil || Digest(data) != f.Hash {
			return e.rollback(j)
		}
		if !f.ObservedExisted || f.ObservedHash != f.Hash || f.ObservedMode != f.Mode {
			if err := e.atomic(f.Path, data, f.Mode); err != nil {
				return e.rollback(j)
			}
		}
	}
	j.Phase = "AwaitingConfirmation"
	if e.DeferActivation && j.Changed {
		j.Phase = "Activating"
		return e.save(j)
	}
	if err := e.save(j); err != nil {
		return err
	}
	if j.Changed {
		if err := e.Activate(); err != nil {
			latest, loadErr := e.load()
			if loadErr != nil || latest == nil || latest.Token != j.Token {
				return errors.Join(err, loadErr)
			}
			j = latest
			j.Reason = "CandidateActivation"
			return e.rollback(j)
		}
	}
	return nil
}

//nolint:gocyclo // Existing safety-check sequence; split only with dedicated tests.
func (e *Engine) rollback(j *journal) error {
	if err := e.validateProtectedSwitchlet(j, "old", j.Files); err != nil {
		return err
	}
	if j.Phase != "RollingBack" && e.ProcessID != nil {
		j.RollbackPID = e.ProcessID()
	}
	j.Phase = "RollingBack"
	if err := e.save(j); err != nil {
		return err
	}
	if j.RollbackActivated {
		if err := e.Health(); err != nil {
			return fmt.Errorf("recovery health not yet verified")
		}
		j.Phase = "RolledBack"
		if err := e.save(j); err != nil {
			return err
		}
		return e.release(j)
	}
	for i, f := range j.Files {
		if f.Existed {
			b, _, err := e.read(e.storage(j, "old", i))
			if err != nil || Digest(b) != f.PreviousHash {
				return fmt.Errorf("protected recovery content unavailable")
			}
			if err := e.atomic(f.Path, b, f.PreviousMode); err != nil {
				return err
			}
		} else {
			if err := e.safe(f.Path); err != nil {
				return err
			}
			if err := e.root.Remove(f.Path); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
			if err := e.syncDir(path.Dir(f.Path)); err != nil {
				return err
			}
		}
	}
	if j.Changed || rollbackChanged(j) {
		if e.PauseRuntime {
			return ErrActivationPending
		}
		if err := e.Activate(); err != nil {
			return fmt.Errorf("recovery activation failed")
		}
		latest, err := e.load()
		if err != nil || latest == nil || latest.Token != j.Token {
			return fmt.Errorf("recovery journal changed")
		}
		j = latest
	}
	if e.Finalize != nil {
		if err := e.Finalize(); err != nil {
			return err
		}
	}
	j.RollbackActivated = true
	if err := e.save(j); err != nil {
		return err
	}
	if err := e.Health(); err != nil {
		return fmt.Errorf("recovery health not yet verified")
	}
	j.Phase = "RolledBack"
	if err := e.save(j); err != nil {
		return err
	}
	return e.release(j)
}

// observe reports j, the journal of an earlier or the same request as b.
func (e *Engine) observe(b Bundle, j *journal) (*Result, error) {
	if j.Owner != b.Owner || j.Target != b.Target {
		return nil, fmt.Errorf("artifact ownership conflict")
	}
	if j.Identity != b.Identity() {
		return &Result{Phase: j.Phase, Reason: j.Reason, Token: j.Token, Identity: j.Identity}, nil
	}
	return e.observeOwned(j)
}

// observeOwned reads back the files and the runtime of j.
func (e *Engine) observeOwned(j *journal) (*Result, error) {
	r := &Result{Phase: j.Phase, Reason: j.Reason, Token: j.Token, Identity: j.Identity}
	r.Configuration = true
	r.Persistence = true
	for i, f := range j.Files {
		data, mode, err := e.read(f.Path)
		if err != nil || Digest(data) != f.Hash || mode != f.Mode {
			r.Configuration = false
		}
		data, _, err = e.read(e.storage(j, "new", i))
		if err != nil || Digest(data) != f.Hash {
			r.Persistence = false
		}
	}
	r.Runtime = r.Configuration && e.Health() == nil
	r.Persistence = r.Persistence && j.Phase == "Confirmed"
	return r, nil
}

// commit makes the healthy candidate of j the confirmed one. now is the time
// of the confirmation, whose verification began at started.
func (e *Engine) commit(j *journal, now, started time.Time) error {
	for i, f := range j.Files {
		data, _, err := e.read(e.storage(j, "new", i))
		if err != nil || Digest(data) != f.Hash {
			return fmt.Errorf("candidate persistence not verified")
		}
	}
	j.Phase = "Confirmed"
	if e.expired(j, now.Add(time.Since(started))) {
		return fmt.Errorf("artifact confirmation expired during health verification")
	}
	j.Active = &bootManifest{Token: j.Token, Files: append([]savedFile(nil), j.Files...), BootID: j.BootID}
	if err := e.save(j); err != nil {
		return err
	}
	if err := e.release(j); err != nil {
		return err
	}
	return e.pruneContent(j)
}
