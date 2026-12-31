// SPDX-License-Identifier: Apache-2.0
package artifact

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/artifactstate"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/host"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn/rehearsal"
)

// The upgrade of the rollback watchdog (cmd/host-recovery).
// docs/design/watchdog-upgrade.md describes the states and what happens after a
// crash at every step. In short:
//
//   - the new version is installed only after it rolled back a prepared
//     generation on this switch, by a rename, while no SwitchConfig transaction
//     is in flight;
//   - from then on a reservation keeps transactions out, until three passes of
//     the timer succeeded, or the previous version is back;
//   - a version that failed is not tried again for the same generation;
//   - the switchlet and the watchdog are never replaced at the same time;
//   - /host is common to the SONiC images of a switch, the installed files are
//     not. An upgrade belongs to the image it began in. Another image ends it
//     only if nothing was installed yet, and otherwise leaves it alone.
//
// Only the supervisor's loop changes files here (TickWatchdog). A request only
// stages.

// Phases of an upgrade of the watchdog. Staged, Installing, RollingBack,
// Confirmed, RolledBack and Conflict mean the same as for a switchlet.
const (
	watchdogStaged      = "Staged"
	watchdogRehearsing  = "Rehearsing"
	watchdogRehearsed   = "Rehearsed"
	watchdogInstalling  = "Installing"
	watchdogProving     = "Proving"
	watchdogRollingBack = "RollingBack"
	watchdogConfirmed   = "Confirmed"
	watchdogRolledBack  = "RolledBack"
	watchdogConflict    = "Conflict"
)

// Reasons of an upgrade of the watchdog that did not end with Confirmed.
const (
	// WatchdogNotStarted: nothing was installed and the new version did not
	// fail. The only reason after which the same generation may be requested
	// again.
	WatchdogNotStarted = "NotStarted"
	// WatchdogRehearsalFailed and WatchdogRehearsalInterrupted: nothing was
	// installed.
	WatchdogRehearsalFailed      = "RehearsalFailed"
	WatchdogRehearsalInterrupted = "RehearsalInterrupted"
	// WatchdogProofFailed: a pass of the installed new version was not good.
	WatchdogProofFailed = "ProofFailed"
	// WatchdogProofTimeout: three good passes did not happen in time.
	WatchdogProofTimeout = "ProofTimeout"
	// WatchdogProofInterrupted: the switch or the supervisor went down.
	WatchdogProofInterrupted = "ProofInterrupted"
	// WatchdogRestoredUnproven: the previous version is installed again, but
	// made no good pass in time.
	WatchdogRestoredUnproven = "RestoredUnproven"
	// WatchdogPreviousDamaged: the previous version cannot be restored.
	WatchdogPreviousDamaged = "PreviousDamaged"
	// WatchdogSourceConflict: somebody else replaced the installed file.
	WatchdogSourceConflict = "SourceConflict"
)

const (
	watchdogProofPasses = 3
	// watchdogWait bounds the wait for the locks and for open transactions.
	watchdogWait = 5 * time.Minute
	// watchdogProofTime is the time for the proof: the timer starts a pass
	// every 5 seconds.
	watchdogProofTime = 3 * time.Minute
	// watchdogRestoreTime is the time for one good pass of the previous version.
	watchdogRestoreTime = 5 * time.Minute

	watchdogDir        = "watchdog"
	watchdogZTPRecord  = "var/lib/sonic-operator/ztp-installed"
	maxWatchdogJournal = 64 << 10
)

var (
	watchdogPath = strings.TrimPrefix(host.RecoveryBinaryFile, "/")
	// watchdogRehearsalPath is where the new version runs from before it is
	// installed: the same filesystem as watchdogPath, another name.
	watchdogRehearsalPath = path.Join(path.Dir(watchdogPath), ".sonic-operator-host-recovery.rehearsal")
	watchdogTxnDir        = strings.TrimPrefix(host.FleetTransactionJournalDir, "/")
)

// WatchdogPass is the last run of the watchdog's service. The times are
// microseconds on systemd's monotonic clock.
type WatchdogPass struct {
	Started  int64
	Finished bool
	Good     bool
}

// WatchdogHost is what the upgrade needs from systemd and the kernel.
type WatchdogHost interface {
	// CheckUnits fails unless the units of the watchdog are the generated ones
	// and its timer is enabled and active.
	CheckUnits(ctx context.Context) error
	LastPass(ctx context.Context) (WatchdogPass, error)
	// Rehearse runs the watchdog at the path program over the scratch directory.
	Rehearse(ctx context.Context, program, dir string) error
	// Monotonic is the present time on the clock of WatchdogPass.
	Monotonic() (int64, error)
}

// watchdogJournal is the journal of the upgrade. Like journal it holds no
// content.
type watchdogJournal struct {
	Version    int    `json:"version"`
	Owner      string `json:"owner"`
	Target     string `json:"target"`
	Generation int64  `json:"generation"`
	Token      string `json:"token"`
	// Image is the SONiC image the upgrade belongs to (Policy.ImageSHA256),
	// ImageName its name in sonic-installer, for messages; empty if unknown.
	Image     string `json:"image"`
	ImageName string `json:"imageName,omitempty"`
	// SHA256 is the new version, Previous the one it replaces.
	SHA256   string `json:"sha256"`
	Previous string `json:"previous"`
	// Groups are the table groups the previous version can restore.
	Groups []string `json:"groups"`
	Phase  string   `json:"phase"`
	Reason string   `json:"reason,omitempty"`
	// Detail is a text for the operator, filtered by SafeText.
	Detail string `json:"detail,omitempty"`
	// BootID and DeadlineUptime bound the present phase.
	BootID         string `json:"bootID"`
	DeadlineUptime int64  `json:"deadlineUptime"`
	// Since is when the installed file was last replaced. Only a pass that
	// started later ran it.
	Since int64 `json:"since,omitempty"`
	// Passes counts the good ones. LastPass is the start of the last one, and
	// Heartbeat the uptime in its heartbeat.
	Passes    int     `json:"passes,omitempty"`
	LastPass  int64   `json:"lastPass,omitempty"`
	Heartbeat float64 `json:"heartbeat,omitempty"`
	// Released says that a settled upgrade holds nothing any more.
	Released bool `json:"released,omitempty"`
	// Kept is the version that an upgrade confirmed last, by Image. ZTP keeps
	// it in that image.
	Kept map[string]string `json:"kept,omitempty"`
}

func (j *watchdogJournal) settled() bool {
	return j.Phase == watchdogConfirmed || j.Phase == watchdogRolledBack || j.Phase == watchdogConflict
}

// final reports that this generation is not installed (again).
func (j *watchdogJournal) final() bool {
	return j.settled() && (j.Phase != watchdogRolledBack || j.Reason != WatchdogNotStarted)
}

// lost reports that a confirmed version is not the installed one any more.
func (j *watchdogJournal) lost(installed string) bool {
	return j.Phase == watchdogConfirmed && installed != j.SHA256
}

func (j *watchdogJournal) valid() bool {
	for image, digest := range j.Kept {
		if !shaPattern.MatchString(image) || !shaPattern.MatchString(digest) {
			return false
		}
	}
	switch j.Phase {
	case watchdogStaged, watchdogRehearsing, watchdogRehearsed, watchdogInstalling, watchdogProving, watchdogRollingBack, watchdogConfirmed, watchdogRolledBack, watchdogConflict:
	default:
		return false
	}
	return j.Version == 1 && j.Owner != "" && len(j.Owner) <= 256 && j.Generation > 0 && tokenPattern.MatchString(j.Token) &&
		shaPattern.MatchString(j.SHA256) && shaPattern.MatchString(j.Previous) && j.SHA256 != j.Previous &&
		shaPattern.MatchString(j.Image) && (j.ImageName == "" || imageNamePattern.MatchString(j.ImageName)) && len(j.Groups) > 0 && j.BootID != "" && j.Passes >= 0 && j.Passes <= watchdogProofPasses
}

// imageNamePattern matches the names that a message may show.
var imageNamePattern = regexp.MustCompile(`^SONiC-OS-[A-Za-z0-9._+-]{1,64}$`)

// imageName is the name of the running SONiC image as sonic-installer lists it,
// or empty.
func (e *Engine) imageName() string {
	data, _, _ := e.read("etc/sonic/sonic_version.yml")
	for line := range strings.Lines(string(data)) {
		if v, ok := strings.CutPrefix(line, "build_version:"); ok {
			if name := "SONiC-OS-" + strings.Trim(strings.TrimSpace(v), `'"`); imageNamePattern.MatchString(name) {
				return name
			}
		}
	}
	return ""
}

// nothingInstalled reports that the journal excludes that the upgrade ever
// replaced the installed file. Installing is saved, and synced, before the first
// write to it (installWatchdogLocked), so every phase before it says so. What the
// journal does not say for certain counts as installed.
// The ZTP script (so_watchdog_state) decides the same.
func (j *watchdogJournal) nothingInstalled() bool {
	switch j.Phase {
	case watchdogStaged, watchdogRehearsing, watchdogRehearsed, watchdogConflict:
		return true
	case watchdogRolledBack:
		return j.Reason == WatchdogNotStarted || j.Reason == WatchdogRehearsalFailed || j.Reason == WatchdogRehearsalInterrupted
	}
	return false
}

// imageKnown reports that the running SONiC image is the one of the policy.
func (e *Engine) imageKnown() bool {
	data, _, err := e.read("etc/sonic/sonic_version.yml")
	return err == nil && shaPattern.MatchString(e.Policy.ImageSHA256) && Digest(data) == e.Policy.ImageSHA256
}

// otherImage says what to do about an upgrade that only another SONiC image than
// the running one can end; nil if there is none. The installed file, the
// unproven one perhaps, is in that image, so nothing may be changed here:
// neither this image's watchdog nor the journal or the reservation. If nothing
// was installed there is nothing to go back to, and this image can end it.
func (e *Engine) otherImage(j *watchdogJournal) error {
	if j == nil || j.Released || j.Image == e.Policy.ImageSHA256 || j.nothingInstalled() && e.imageKnown() {
		return nil
	}
	name := j.ImageName
	if name == "" {
		name = "the other image"
	}
	return fmt.Errorf("a watchdog upgrade did not end in another SONiC image; boot %s to end it. If it is gone, reinstall SONiC through ONIE", name)
}

func (e *Engine) watchdogState(name string) string { return path.Join(e.state, watchdogDir, name) }

func (e *Engine) loadWatchdog() (*watchdogJournal, error) {
	b, mode, err := e.read(e.watchdogState("journal.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("the journal of the watchdog upgrade cannot be read: %w", err)
	}
	j := &watchdogJournal{}
	if mode&0o077 != 0 || len(b) > maxWatchdogJournal || Decode(b, j) != nil || !j.valid() {
		return nil, fmt.Errorf("the journal of the watchdog upgrade is damaged; reinstall SONiC through ONIE")
	}
	return j, nil
}

func (e *Engine) saveWatchdog(j *watchdogJournal) error {
	j.Version = 1
	b, err := json.Marshal(j)
	if err != nil {
		return err
	}
	return e.atomic(e.watchdogState("journal.json"), b, 0600)
}

// watchdogBusy refuses an upgrade of the switchlet while the watchdog is being
// replaced. The caller holds e.mu.
func (e *Engine) watchdogBusy() error {
	j, err := e.loadWatchdog()
	if err != nil {
		return err
	}
	if err := e.otherImage(j); err != nil {
		return err
	}
	if j != nil && !j.Released {
		return fmt.Errorf("an upgrade of the rollback watchdog is in flight")
	}
	return nil
}

// switchletBusy is the opposite. The caller holds e.mu.
func (e *Engine) switchletBusy() error {
	j, err := e.load()
	if err != nil {
		return err
	}
	if j != nil && (!j.settled() || j.Reserved || j.BootPriorPhase != "") {
		return fmt.Errorf("an upgrade of the switchlet is in flight")
	}
	r, err := artifactstate.Read(e.reservationDir())
	if err != nil {
		return err
	}
	if r != nil && r.Phase != "Idle" {
		return fmt.Errorf("another upgrade holds the reservation")
	}
	return nil
}

func (e *Engine) armWatchdog(j *watchdogJournal, d time.Duration) error {
	boot, uptime := e.BootID(), e.Uptime()
	if boot == "" || uptime < 0 {
		return fmt.Errorf("monotonic recovery clock unavailable")
	}
	j.BootID, j.DeadlineUptime = boot, int64(uptime+d)
	return nil
}

func (e *Engine) watchdogExpired(j *watchdogJournal) bool {
	uptime := e.Uptime()
	return j.BootID != e.BootID() || uptime < 0 || int64(uptime) >= j.DeadlineUptime
}

// engineClock is the clock of e for package txn.
type engineClock struct{ e *Engine }

func (c engineClock) Now() (txn.BootTime, error) {
	uptime := c.e.Uptime()
	if uptime < 0 {
		return txn.BootTime{}, fmt.Errorf("monotonic recovery clock unavailable")
	}
	return txn.BootTime{ID: c.e.BootID(), Seconds: uptime.Seconds()}, nil
}

func (e *Engine) transactionDir() string { return filepath.Join(e.root.Name(), watchdogTxnDir) }

// installedWatchdogWorks checks that there is a good version to go back to, and
// returns the table groups it can restore.
func (e *Engine) installedWatchdogWorks(ctx context.Context) ([]string, error) {
	if err := e.Watchdog.CheckUnits(ctx); err != nil {
		return nil, err
	}
	p, err := e.Watchdog.LastPass(ctx)
	if err != nil {
		return nil, err
	}
	if p.Finished && !p.Good {
		return nil, fmt.Errorf("the last pass of the installed rollback watchdog failed; see journalctl -u sonic-operator-host-recovery.service")
	}
	dir := e.transactionDir()
	if err := (&txn.HeartbeatWatchdog{Dir: dir, Clock: engineClock{e}}).Ready(ctx); err != nil {
		return nil, fmt.Errorf("the installed rollback watchdog does not work: %w", err)
	}
	hb, err := txn.ReadHeartbeat(dir)
	if err != nil {
		return nil, err
	}
	if len(hb.Groups) == 0 {
		return nil, fmt.Errorf("the installed rollback watchdog restores no table group")
	}
	return hb.Groups, nil
}

// knownWatchdog reports whether ZTP installed the watchdog with the digest have,
// or an upgrade confirmed it, in this SONiC image.
func (e *Engine) knownWatchdog(old *watchdogJournal, have string) bool {
	if old != nil && old.Kept[e.Policy.ImageSHA256] == have {
		return true
	}
	record, _, err := e.read(watchdogZTPRecord)
	return err == nil && slices.Contains(strings.Split(string(record), "\n"), have+"  "+host.RecoveryBinaryFile)
}

// WatchdogRelease is a declared version of the watchdog.
type WatchdogRelease struct {
	Owner      string
	Target     string
	Generation int64
	SHA256     string
}

// replaces decides whether r may follow old. again means that r is old and is
// not carried out twice. A version that failed never is. One that was confirmed
// is, if it is not the installed one any more: the switch runs another SONiC
// image now, or ZTP installed another version.
func (r WatchdogRelease) replaces(old *watchdogJournal, installed string) (again bool, err error) {
	same := old.Owner == r.Owner && old.Generation == r.Generation
	switch {
	case same && old.SHA256 != r.SHA256:
		return false, fmt.Errorf("the declared watchdog changed without a new generation")
	case same && (!old.Released || old.final() && !old.lost(installed)):
		return true, nil
	case !old.Released:
		return false, fmt.Errorf("another upgrade of the rollback watchdog is in flight")
	case old.Owner == r.Owner && old.Generation > r.Generation:
		return false, fmt.Errorf("a newer generation of the watchdog was declared before")
	}
	return false, nil
}

// replaceableWatchdog returns the installed version, which may be replaced by the
// one with the digest want, and the table groups it can restore.
func (e *Engine) replaceableWatchdog(ctx context.Context, old *watchdogJournal, want string) ([]byte, []string, error) {
	if _, err := e.root.Lstat(strings.TrimPrefix(host.RecoveryBootstrapDir, "/")); !errors.Is(err, fs.ErrNotExist) {
		return nil, nil, fmt.Errorf("the rollback watchdog of this switch belongs to a SwitchArtifact bootstrap; reinstall SONiC through ONIE")
	}
	previous, mode, err := e.read(watchdogPath)
	if err != nil || mode != 0755 {
		return nil, nil, fmt.Errorf("the installed rollback watchdog cannot be read, or its mode is not 0755")
	}
	have := Digest(previous)
	if have == want {
		return nil, nil, fmt.Errorf("this rollback watchdog is installed already")
	}
	if !e.knownWatchdog(old, have) {
		return nil, nil, fmt.Errorf("the installed rollback watchdog was neither installed by ZTP nor confirmed by an upgrade; run ZTP again")
	}
	groups, err := e.installedWatchdogWorks(ctx)
	return previous, groups, err
}

// StageWatchdog stages r, whose content is in the content store. Nothing runs
// and nothing is installed before the next TickWatchdog.
func (e *Engine) StageWatchdog(ctx context.Context, r WatchdogRelease) error {
	if err := e.mu.LockContext(ctx); err != nil {
		return err
	}
	defer e.mu.Unlock()
	defer e.bindRequest(ctx)()
	if e.Watchdog == nil || e.BootID == nil || e.Uptime == nil {
		return fmt.Errorf("this supervisor cannot upgrade the rollback watchdog")
	}
	if r.Owner == "" || len(r.Owner) > 256 || len(r.Target) > 1024 || r.Generation < 1 || !shaPattern.MatchString(r.SHA256) {
		return fmt.Errorf("invalid watchdog release")
	}
	old, err := e.loadWatchdog()
	if err != nil {
		return err
	}
	if !shaPattern.MatchString(e.Policy.ImageSHA256) {
		return fmt.Errorf("the SONiC image of this switch is unknown; run ZTP again")
	}
	if err := e.otherImage(old); err != nil {
		return err
	}
	if old != nil {
		installed, _, _ := e.read(watchdogPath)
		if again, err := r.replaces(old, Digest(installed)); again || err != nil {
			return err
		}
	}
	if err := e.switchletBusy(); err != nil {
		return err
	}
	if e.Preflight != nil {
		if err := e.Preflight(Bundle{}); err != nil {
			return err
		}
	}
	previous, groups, err := e.replaceableWatchdog(ctx, old, r.SHA256)
	if err != nil {
		return err
	}
	data, err := readContent(ctx, e.root.Name(), r.SHA256)
	if err != nil {
		return err
	}
	if !strings.Contains(string(data), rehearsal.Protocol) {
		return fmt.Errorf("the declared rollback watchdog cannot be rehearsed; it is older than this feature")
	}
	if err := validateExecutable("watchdog", data); err != nil {
		return err
	}
	if err := e.stagingSpace([]stagedPlan{{file: File{Data: data}, record: savedFile{Path: watchdogPath}, previous: previous}}); err != nil {
		return err
	}
	token, err := newToken()
	if err != nil {
		return err
	}
	j := &watchdogJournal{Owner: r.Owner, Target: r.Target, Generation: r.Generation, Token: token, Image: e.Policy.ImageSHA256, ImageName: e.imageName(), SHA256: r.SHA256, Previous: Digest(previous), Groups: groups, Phase: watchdogStaged}
	if old != nil {
		j.Kept = old.Kept
	}
	if err := e.armWatchdog(j, watchdogWait); err != nil {
		return err
	}
	// The journal comes last: until then the last upgrade is settled and needs
	// neither file.
	if err := e.atomic(e.watchdogState("new"), data, 0600); err != nil {
		return err
	}
	if err := e.atomic(e.watchdogState("old"), previous, 0600); err != nil {
		return err
	}
	if err := e.saveWatchdog(j); err != nil {
		return err
	}
	e.noteWatchdog(j)
	return nil
}

func (e *Engine) noteWatchdog(j *watchdogJournal) {
	if e.Logf == nil {
		return
	}
	line := fmt.Sprintf("upgrade of the rollback watchdog to %s: %s", j.SHA256, j.Phase)
	if j.Reason != "" {
		line += ", " + j.Reason
	}
	if j.Detail != "" {
		line += ": " + j.Detail
	}
	e.Logf("%s", line)
}

// setWatchdog saves j in another phase.
func (e *Engine) setWatchdog(j *watchdogJournal, phase, reason, detail string) error {
	j.Phase, j.Reason, j.Detail = phase, reason, SafeText(detail)
	if err := e.saveWatchdog(j); err != nil {
		return err
	}
	e.noteWatchdog(j)
	return nil
}

// TickWatchdog is one step of the upgrade. Only the loop of the supervisor
// calls it, before Tick and RestoreBoot, which must wait while it reports busy.
func (e *Engine) TickWatchdog(ctx context.Context) (busy bool, err error) {
	if e.Watchdog == nil {
		return false, nil
	}
	if err := e.mu.LockContext(ctx); err != nil {
		return true, err
	}
	j, err := e.loadWatchdog()
	e.mu.Unlock()
	switch {
	case err != nil:
		return true, err
	case j == nil || j.Released:
		return false, nil
	case e.otherImage(j) != nil:
		return true, e.otherImage(j)
	case j.settled():
		return true, e.releaseWatchdog(ctx, j)
	case j.Image != e.Policy.ImageSHA256:
		// Nothing was installed (otherImage). Not a failure of the new version,
		// which may be requested again, in this image too.
		return true, e.lockedWatchdog(ctx, func() error {
			return e.setWatchdog(j, watchdogRolledBack, WatchdogNotStarted, "the switch booted another SONiC image before the installation")
		})
	}
	switch j.Phase {
	case watchdogStaged, watchdogRehearsed:
		// Nothing is started while the installed version fails too, for example
		// because Redis is down: that says nothing about the new one.
		_, waits := e.installedWatchdogWorks(ctx)
		if e.watchdogExpired(j) {
			detail := "a SwitchConfig transaction or another writer did not leave the switch free in time"
			if waits != nil {
				detail = waits.Error()
			}
			if j.BootID != e.BootID() {
				detail = "the switch rebooted before the installation"
			}
			return true, e.lockedWatchdog(ctx, func() error { return e.setWatchdog(j, watchdogRolledBack, WatchdogNotStarted, detail) })
		}
		// The rehearsal takes long, and must not hold up the start of the
		// switchlet, which waits for this supervisor.
		if e.PauseRuntime || waits != nil {
			return true, waits
		}
		if j.Phase == watchdogStaged {
			return true, e.rehearseWatchdog(ctx, j)
		}
		return true, e.installWatchdog(ctx, j)
	case watchdogRehearsing:
		// The supervisor or the switch went down, perhaps because of the
		// rehearsal.
		return true, e.lockedWatchdog(ctx, func() error {
			return e.setWatchdog(j, watchdogRolledBack, WatchdogRehearsalInterrupted, "")
		})
	}
	return true, e.lockedWatchdog(ctx, func() error {
		switch j.Phase {
		case watchdogInstalling:
			return e.rollBackWatchdog(ctx, j, WatchdogProofInterrupted, "")
		case watchdogProving:
			return e.proveWatchdog(ctx, j)
		}
		return e.rollBackWatchdog(ctx, j, j.Reason, j.Detail)
	})
}

func (e *Engine) lockedWatchdog(ctx context.Context, action func() error) error {
	if err := e.mu.LockContext(ctx); err != nil {
		return err
	}
	defer e.mu.Unlock()
	return action()
}

// rehearseWatchdog runs the new version over a scratch journal. It holds no
// lock meanwhile: requests are answered, and a real pass is not held up.
func (e *Engine) rehearseWatchdog(ctx context.Context, j *watchdogJournal) error {
	if entry, err := txn.InFlight(e.transactionDir()); err != nil || entry != nil {
		return err // Looked at again; the deadline ends the wait.
	}
	scratch := e.watchdogState("rehearsal")
	if err := e.lockedWatchdog(ctx, func() error {
		data, _, err := e.read(e.watchdogState("new"))
		if err != nil || Digest(data) != j.SHA256 {
			return e.setWatchdog(j, watchdogRolledBack, WatchdogNotStarted, "the stored copy is damaged")
		}
		if err := e.root.RemoveAll(scratch); err != nil {
			return err
		}
		if err := e.atomic(watchdogRehearsalPath, data, 0700); err != nil {
			return err
		}
		return e.setWatchdog(j, watchdogRehearsing, "", "")
	}); err != nil || j.Phase != watchdogRehearsing {
		return err
	}
	dir := filepath.Join(e.root.Name(), scratch)
	err := rehearsal.Prepare(ctx, dir, j.Groups)
	if err == nil {
		err = e.Watchdog.Rehearse(ctx, filepath.Join(e.root.Name(), watchdogRehearsalPath), dir)
	}
	if err == nil {
		err = rehearsal.Check(dir, j.Groups)
	}
	return e.lockedWatchdog(ctx, func() error {
		if err != nil {
			return e.setWatchdog(j, watchdogRolledBack, WatchdogRehearsalFailed, err.Error())
		}
		if err := e.armWatchdog(j, watchdogWait); err != nil {
			return err
		}
		return e.setWatchdog(j, watchdogRehearsed, "", "")
	})
}

// installWatchdog makes the reservation and installs the new version while it
// holds every writer lock and no transaction is in flight.
func (e *Engine) installWatchdog(ctx context.Context, j *watchdogJournal) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	guard := e.MutationGuard
	if guard == nil {
		return fmt.Errorf("cooperating writer fence required")
	}
	err := txn.WhileSettled(ctx, e.transactionDir(), func() error {
		return guard(ctx, func() error {
			return e.lockedWatchdog(ctx, func() error { return e.installWatchdogLocked(j) })
		})
	})
	if errors.Is(err, txn.ErrInFlight) || errors.Is(err, artifactstate.ErrForeignPending) {
		return nil // Looked at again; the deadline ends the wait.
	}
	return err
}

func (e *Engine) installWatchdogLocked(j *watchdogJournal) error {
	r, err := artifactstate.Read(e.reservationDir())
	if err != nil {
		return err
	}
	if r != nil && r.Phase != "Idle" && r.Token != j.Token {
		return fmt.Errorf("another upgrade holds the reservation")
	}
	installed, mode, err := e.read(watchdogPath)
	if err != nil || mode != 0755 || Digest(installed) != j.Previous {
		return e.setWatchdog(j, watchdogConflict, WatchdogSourceConflict, "")
	}
	data, _, err := e.read(e.watchdogState("new"))
	previous, _, oldErr := e.read(e.watchdogState("old"))
	if err != nil || oldErr != nil || Digest(data) != j.SHA256 || Digest(previous) != j.Previous {
		return e.setWatchdog(j, watchdogRolledBack, WatchdogNotStarted, "a stored copy is damaged")
	}
	if err := e.stagingSpace([]stagedPlan{{file: File{Data: data}, record: savedFile{Path: watchdogPath}, previous: previous}}); err != nil {
		return err
	}
	if err := e.reserveWatchdog(j, "Active"); err != nil {
		return err
	}
	if err := e.setWatchdog(j, watchdogInstalling, "", ""); err != nil {
		return err
	}
	if err := e.replaceWatchdog(j, data, watchdogProofTime); err != nil {
		return err // The next step goes back.
	}
	return e.setWatchdog(j, watchdogProving, "", "")
}

// replaceWatchdog renames data into place, unless it is there already. The
// passes that count start now.
func (e *Engine) replaceWatchdog(j *watchdogJournal, data []byte, d time.Duration) error {
	if have, mode, err := e.read(watchdogPath); err != nil || mode != 0755 || Digest(have) != Digest(data) {
		if err := e.atomic(watchdogPath, data, 0755); err != nil {
			return err
		}
	}
	// The heartbeat is read first: a pass that starts after since writes a newer
	// one.
	heartbeat := 0.0
	if hb, err := txn.ReadHeartbeat(e.transactionDir()); err == nil && hb.BootID == e.BootID() {
		heartbeat = hb.Uptime
	}
	since, err := e.Watchdog.Monotonic()
	if err != nil {
		return err
	}
	j.Since, j.Passes, j.LastPass, j.Heartbeat = since, 0, 0, heartbeat
	return e.armWatchdog(j, d)
}

func (e *Engine) reserveWatchdog(j *watchdogJournal, phase string) error {
	return artifactstate.Store(e.reservationDir(), artifactstate.Reservation{Version: 1, Owner: j.Owner, Token: j.Token, Manifest: j.SHA256, Phase: phase})
}

// proveWatchdog looks at the last pass of the new version. The first one that
// is not good ends the proof.
func (e *Engine) proveWatchdog(ctx context.Context, j *watchdogJournal) error {
	if j.BootID != e.BootID() {
		return e.rollBackWatchdog(ctx, j, WatchdogProofInterrupted, "")
	}
	// The reservation keeps transactions out. If there is one all the same,
	// the version that is known to work must take care of it.
	if entry, err := txn.InFlight(e.transactionDir()); err != nil || entry != nil {
		return e.rollBackWatchdog(ctx, j, WatchdogProofFailed, "the transaction journal is not empty, or cannot be read")
	}
	p, err := e.Watchdog.LastPass(ctx)
	hb, hbErr := txn.ReadHeartbeat(e.transactionDir())
	if err == nil {
		// The heartbeat is that of p only if no other pass ran meanwhile. If one
		// did, the next step looks at that one.
		var again WatchdogPass
		if again, err = e.Watchdog.LastPass(ctx); again != p {
			p.Finished = false
		}
	}
	if err == nil && p.Finished && p.Started > j.Since && p.Started != j.LastPass {
		if hbErr != nil {
			hb = txn.Heartbeat{}
		}
		if why := e.badPass(j, p, hb); why != "" {
			return e.rollBackWatchdog(ctx, j, WatchdogProofFailed, why)
		}
		if j.LastPass, j.Passes = p.Started, j.Passes+1; j.Passes < watchdogProofPasses {
			return e.saveWatchdog(j)
		}
		if err := e.Watchdog.CheckUnits(ctx); err != nil {
			return e.rollBackWatchdog(ctx, j, WatchdogProofFailed, err.Error())
		}
		if j.Kept == nil {
			j.Kept = map[string]string{}
		}
		j.Kept[j.Image] = j.SHA256
		return e.setWatchdog(j, watchdogConfirmed, "", "")
	}
	if e.watchdogExpired(j) {
		return e.rollBackWatchdog(ctx, j, WatchdogProofTimeout, "")
	}
	return err
}

// badPass says why the finished pass p of the new version, which wrote hb, does
// not count. A good one moves the heartbeat of j on.
func (e *Engine) badPass(j *watchdogJournal, p WatchdogPass, hb txn.Heartbeat) string {
	if !p.Good {
		return "a pass of the new version failed"
	}
	if installed, mode, err := e.read(watchdogPath); err != nil || mode != 0755 || Digest(installed) != j.SHA256 {
		return "somebody else changed the installed file"
	}
	if hb.BootID != e.BootID() || hb.Uptime <= j.Heartbeat {
		return "a pass of the new version wrote no heartbeat"
	}
	for _, g := range j.Groups {
		if !slices.Contains(hb.Groups, g) {
			return "the new version cannot restore every table group of the previous one"
		}
	}
	j.Heartbeat = hb.Uptime
	return ""
}

// rollBackWatchdog puts the previous version back, and ends the upgrade after a
// good pass of it. It needs no writer lock: the previous version is the one
// known to work, whatever else happens on the switch.
func (e *Engine) rollBackWatchdog(ctx context.Context, j *watchdogJournal, reason, detail string) error {
	if j.Phase != watchdogRollingBack {
		j.Since = 0
		if err := e.setWatchdog(j, watchdogRollingBack, reason, detail); err != nil {
			return err
		}
	}
	previous, mode, err := e.read(watchdogPath)
	restored := err == nil && mode == 0755 && Digest(previous) == j.Previous
	if !restored || j.Since == 0 || j.BootID != e.BootID() {
		if !restored {
			previous, _, err = e.read(e.watchdogState("old"))
		}
		if err != nil || Digest(previous) != j.Previous {
			if j.Reason != WatchdogPreviousDamaged {
				if err := e.setWatchdog(j, watchdogRollingBack, WatchdogPreviousDamaged, ""); err != nil {
					return err
				}
			}
			return fmt.Errorf("the saved copy of the previous rollback watchdog is damaged; the switchlet applies nothing until SONiC is reinstalled through ONIE")
		}
		if err := e.replaceWatchdog(j, previous, watchdogRestoreTime); err != nil {
			return err
		}
		return e.saveWatchdog(j)
	}
	p, err := e.Watchdog.LastPass(ctx)
	if err == nil && p.Finished && p.Good && p.Started > j.Since {
		return e.setWatchdog(j, watchdogRolledBack, j.Reason, j.Detail)
	}
	if e.watchdogExpired(j) {
		return e.setWatchdog(j, watchdogRolledBack, WatchdogRestoredUnproven, "first reason: "+j.Reason)
	}
	return err
}

// releaseWatchdog ends a settled upgrade: transactions may start again, and the
// copies are deleted. The copies are on /host. The program of the rehearsal is in
// the image of the upgrade; another image cannot reach it. No unit starts it, and
// the next rehearsal there replaces it.
func (e *Engine) releaseWatchdog(ctx context.Context, j *watchdogJournal) error {
	r, err := artifactstate.Read(e.reservationDir())
	if err != nil {
		return err
	}
	if r != nil && r.Phase != "Idle" && r.Token == j.Token {
		if e.MutationGuard == nil {
			return fmt.Errorf("cooperating writer fence required")
		}
		idle := func() error { return e.reserveWatchdog(j, "Idle") }
		err := e.MutationGuard(ctx, idle)
		if errors.Is(err, artifactstate.ErrForeignPending) && e.SwitchletRecoveryGuard != nil {
			err = e.SwitchletRecoveryGuard(ctx, r.Owner, r.Token, r.Manifest, idle)
		}
		if err != nil {
			return err
		}
	}
	return e.lockedWatchdog(ctx, func() error {
		leftovers := []string{e.watchdogState("rehearsal"), e.watchdogState("new"), e.watchdogState("old")}
		if j.Image == e.Policy.ImageSHA256 {
			leftovers = append(leftovers, watchdogRehearsalPath)
		}
		for _, p := range leftovers {
			if err := e.root.RemoveAll(p); err != nil {
				return err
			}
		}
		j.Released = true
		return e.saveWatchdog(j)
	})
}
