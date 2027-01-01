// SPDX-License-Identifier: Apache-2.0

package switchlet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"sync/atomic"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/cache"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

// The switchlet's part in replacing itself.
//
// It reads the SwitchArtifact of its own name. For a generation that the
// manager released it downloads the declared binary, checks its digest and
// asks the artifact supervisor to install it. From then on the supervisor's
// journal decides what happens, and whichever switchlet runs reports it here.
//
// Before a release is requested, status.switchlet says Preparing for it. That
// write is refused when the object was changed or deleted in between, and the
// manager keeps a deleted object, and with it the spine and MLAG gate, until
// the report is settled. So no upgrade starts that the manager does not see.
//
// A release may declare a rollback watchdog as well: upgrade_watchdog.go.

// Reasons of status.switchlet that the switchlet itself reports.
const (
	UpgradeReasonDownloadFailed = "DownloadFailed"
	UpgradeReasonDigestMismatch = "DigestMismatch"
	UpgradeReasonRefused        = "Refused"
	UpgradeReasonAlreadyRunning = "AlreadyRunning"
	UpgradeReasonWaiting        = "WaitingForPreviousRelease"
)

// reasonHealthUnverified is the supervisor's.
const reasonHealthUnverified = "HealthUnverified"

const (
	defaultUpgradePoll = 5 * time.Second
	upgradeIdlePoll    = 5 * time.Minute
)

// ErrUpgradeDigest is returned by Upgrader.Fetch for bytes with another
// digest than the declared one.
var ErrUpgradeDigest = errors.New("the downloaded file does not have the declared SHA-256 digest; it was deleted and not run")

// UpgradeRequest is one declared release of this switch.
type UpgradeRequest struct {
	Owner      string
	Target     string
	Generation int64
	SHA256     string
}

// UpgradeState is the last release in the supervisor's journal.
type UpgradeState struct {
	// Enabled says that the supervisor accepts requests.
	Enabled    bool
	Owner      string
	Generation int64
	SHA256     string
	Phase      string
	Reason     string
	Attempt    int
	// Settled: nothing is in flight. Final: the generation is confirmed or
	// not installed again.
	Settled, Final bool
}

// Upgrader is the switch's artifact supervisor and its content store.
type Upgrader interface {
	State(ctx context.Context) (*UpgradeState, error)
	// Fetch downloads the binary into the content store and checks its
	// digest. Its errors must not show the URL's query.
	Fetch(ctx context.Context, url, sha256 string) error
	// Install asks for the fetched binary. The supervisor installs it later
	// and restarts the switchlet.
	Install(ctx context.Context, r UpgradeRequest) (*UpgradeState, error)
	// Running is the SHA-256 digest of the executable of this process.
	Running() (string, error)
	// WatchdogState and InstallWatchdog are State and Install for the rollback
	// watchdog. A supervisor that cannot replace it is not Enabled.
	WatchdogState(ctx context.Context) (*WatchdogState, error)
	InstallWatchdog(ctx context.Context, r UpgradeRequest) (*WatchdogState, error)
}

type upgradeRunner struct {
	informer cache.SharedIndexInformer
	wake     chan struct{}
	// enabled is what the supervisor said last.
	enabled atomic.Bool
	// watchdog is the same for the rollback watchdog.
	watchdog atomic.Bool
	noted    string
}

func (s *Switchlet) newUpgradeRunner() error {
	lw := cache.NewListWatchFromClient(s.clients.switchConfigs, "switchartifacts", s.cfg.Namespace, fields.OneTermEqualSelector("metadata.name", s.cfg.Name))
	r := &upgradeRunner{wake: make(chan struct{}, 1)}
	r.informer = cache.NewSharedIndexInformer(lw, &api.SwitchArtifact{}, 10*time.Minute, cache.Indexers{})
	if err := r.informer.SetWatchErrorHandlerWithContext(func(ctx context.Context, rf *cache.Reflector, err error) {
		cache.DefaultWatchErrorHandler(ctx, rf, err)
		s.upgradeRefused(err)
	}); err != nil {
		return err
	}
	notify := func(any) {
		select {
		case r.wake <- struct{}{}:
		default:
		}
	}
	if _, err := r.informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    notify,
		UpdateFunc: func(_, obj any) { notify(obj) },
	}); err != nil {
		return err
	}
	s.upgrades = r
	return nil
}

// upgradeRefused handles a refused request for the SwitchArtifact. A 403 says
// nothing about the identity here: a manager older than this switchlet did
// not grant the access.
func (s *Switchlet) upgradeRefused(err error) {
	if apierrors.IsUnauthorized(err) {
		s.refused(err)
	}
}

func (s *Switchlet) upgradesEnabled() bool { return s.upgrades != nil && s.upgrades.enabled.Load() }

func (s *Switchlet) runUpgrades(ctx context.Context) {
	r := s.upgrades
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); r.informer.Run(ctx.Done()) }()
	defer wg.Wait()
	backoff := s.cfg.MinBackoff
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-r.wake:
		case <-timer.C:
		}
		retry := s.SyncUpgrade(ctx)
		if retry == retryBackoff {
			timer.Reset(backoff)
			backoff = min(backoff*2, s.cfg.MaxBackoff)
			continue
		}
		backoff = s.cfg.MinBackoff
		if retry == 0 {
			retry = upgradeIdlePoll
		}
		timer.Reset(retry)
	}
}

// noteUpgrade logs a line when it changes, not on every attempt.
func (s *Switchlet) noteUpgrade(format string, args ...any) {
	line := fmt.Sprintf(format, args...)
	if line != s.upgrades.noted {
		s.cfg.Logf("switchlet upgrade: %s", line)
		s.upgrades.noted = line
	}
}

func (s *Switchlet) currentArtifact() *api.SwitchArtifact {
	obj, ok, err := s.upgrades.informer.GetStore().GetByKey(s.cfg.Namespace + "/" + s.cfg.Name)
	if err != nil || !ok {
		return nil
	}
	a, ok := obj.(*api.SwitchArtifact)
	if !ok {
		return nil
	}
	return a.DeepCopy()
}

// upgradeWanted reports whether the manager released the current generation
// of a and nobody withdrew it.
func (s *Switchlet) upgradeWanted(a *api.SwitchArtifact) bool {
	return a.Spec.Switchlet != nil && a.DeletionTimestamp == nil && a.Status.ReleasedGeneration == a.Generation && a.Generation > 0 &&
		a.Spec.ManagementPolicy == "Manage" && a.Spec.SwitchName == s.cfg.Name
}

// SyncUpgrade makes one pass over the switch's SwitchArtifact. It returns 0
// when nothing is left to do until the object changes, a positive duration to
// look again after it, or retryBackoff.
func (s *Switchlet) SyncUpgrade(ctx context.Context) time.Duration {
	st, err := s.cfg.Upgrader.State(ctx)
	if err != nil {
		s.noteUpgrade("the artifact supervisor does not answer: %v", err)
		return retryBackoff
	}
	if s.upgrades.enabled.Swap(st.Enabled) != st.Enabled {
		s.poke() // The capability in SwitchConfig status changed.
	}
	wd, wdErr := s.syncWatchdogState(ctx)
	if !s.upgrades.informer.HasSynced() {
		return time.Second
	}
	a := s.currentArtifact()
	if a == nil || a.Spec.Switchlet == nil || !st.Enabled {
		return 0
	}
	if wdErr == nil {
		if wd.Owner == string(a.UID) && !wd.Settled {
			return s.reportWatchdogInFlight(ctx, a, wd)
		}
		s.refreshWatchdog(ctx, a, wd)
	}
	mine := st.Owner == string(a.UID)
	if mine && !st.Settled {
		return s.reportUpgrade(ctx, a, stateReport(st), s.cfg.UpgradePoll)
	}
	released := a.Status.ReleasedGeneration
	attempt := int32(1)
	if mine && st.Generation == released {
		if attempt = int32(st.Attempt) + 1; st.Final || !s.upgradeWanted(a) {
			return s.reportUpgrade(ctx, a, stateReport(st), 0)
		}
		// Tried again: say so once, then go on. A Preparing report of the next
		// attempt is the claim below, already written.
		if cur := a.Status.Switchlet; cur == nil || cur.Generation != st.Generation || cur.Phase != api.ArtifactSwitchletPreparing || cur.Attempt != attempt {
			if want := stateReport(st); !s.upgradeReported(a, want) {
				return s.reportUpgrade(ctx, a, want, s.cfg.UpgradePoll)
			}
		}
	}
	if !s.upgradeWanted(a) {
		return s.withdrawUpgrade(ctx, a, wd, wdErr)
	}
	if cur := a.Status.Switchlet; cur != nil && cur.Generation == a.Generation && cur.Final {
		// Decided before, by a switch that lost its journal since. A
		// generation is carried out once, but what runs now is reported.
		return s.reportUpgrade(ctx, a, *cur, 0)
	}
	return s.startUpgrade(ctx, a, st, attempt, func() (bool, time.Duration) { return s.syncWatchdog(ctx, a, wd, wdErr) })
}

// withdrawUpgrade reports that a released generation, or one that was being
// prepared, is not installed.
func (s *Switchlet) withdrawUpgrade(ctx context.Context, a *api.SwitchArtifact, wd *WatchdogState, wdErr error) time.Duration {
	gen, cur := a.Status.ReleasedGeneration, a.Status.Switchlet
	preparing := cur != nil && cur.Phase == api.ArtifactSwitchletPreparing
	switch {
	case preparing:
		gen = cur.Generation
	case a.DeletionTimestamp == nil || gen == 0 || (cur != nil && cur.Generation == gen):
		return 0
	}
	report := api.ArtifactSwitchletStatus{Generation: gen, SHA256: reportedSHA(a, gen), Phase: api.ArtifactSwitchletWithdrawn}
	watchdog, message, known := withdrawnWatchdog(a, gen, wd, wdErr)
	if !known {
		s.noteUpgrade("generation %d is withdrawn; what became of its rollback watchdog is not known yet: %v", gen, wdErr)
		return retryBackoff
	}
	if report.Message = message; watchdog == nil {
		return s.reportUpgrade(ctx, a, report, 0)
	}
	return s.reportBoth(ctx, a, report, watchdog, 0)
}

func reportedSHA(a *api.SwitchArtifact, gen int64) string {
	if cur := a.Status.Switchlet; cur != nil && cur.Generation == gen {
		return cur.SHA256
	}
	return a.Spec.Switchlet.SHA256
}

func (s *Switchlet) startUpgrade(ctx context.Context, a *api.SwitchArtifact, st *UpgradeState, attempt int32, watchdog func() (done bool, after time.Duration)) time.Duration {
	want := a.Spec.Switchlet
	report := api.ArtifactSwitchletStatus{Generation: a.Generation, SHA256: want.SHA256, Phase: api.ArtifactSwitchletPreparing, Attempt: attempt}
	if !st.Settled {
		report.Reason, report.Message = UpgradeReasonWaiting, "the release of another SwitchArtifact is still in flight on the switch"
		return s.reportUpgrade(ctx, a, report, s.cfg.UpgradePoll)
	}
	running, err := s.cfg.Upgrader.Running()
	if err != nil {
		s.noteUpgrade("%v", err)
		return retryBackoff
	}
	if running == want.SHA256 && a.Spec.Watchdog == nil {
		return s.alreadyRunning(ctx, a, report)
	}
	// The claim: see the top of this file.
	if cur := a.Status.Switchlet; cur == nil || cur.Generation != a.Generation || cur.Phase != api.ArtifactSwitchletPreparing || cur.Attempt != attempt {
		// The manager withdraws a release that was not taken up once it sees
		// the pause. Until then the release is left alone here. Without a
		// SwitchConfig (errPauseUnknown) the manager's own check before the
		// release stands: a switch whose configuration does not compile must
		// still get a new switchlet.
		if err := s.checkPause(ctx); err != nil && !errors.Is(err, errPauseUnknown) {
			s.noteUpgrade("generation %d is not started: %v", a.Generation, err)
			return retryBackoff
		}
		if err := s.patchUpgrade(ctx, a, report); err != nil {
			s.noteUpgrade("not started, the report could not be written: %v", err)
			return retryBackoff
		}
		claim := report
		a.Status.Switchlet = &claim
	}
	if a.Spec.Watchdog != nil {
		if done, after := watchdog(); !done {
			return after
		}
		if running == want.SHA256 {
			return s.alreadyRunning(ctx, a, report)
		}
	}
	failed := func(reason string, err error) time.Duration {
		s.noteUpgrade("generation %d is not installed yet: %v", a.Generation, err)
		report.Reason, report.Message = reason, truncate(err.Error(), 1024)
		_ = s.reportUpgrade(ctx, a, report, 0)
		return retryBackoff
	}
	if err := s.cfg.Upgrader.Fetch(ctx, want.URL, want.SHA256); err != nil {
		if errors.Is(err, ErrUpgradeDigest) {
			return failed(UpgradeReasonDigestMismatch, err)
		}
		return failed(UpgradeReasonDownloadFailed, err)
	}
	cur, stands, err := s.releaseStands(ctx, a)
	if err != nil {
		s.noteUpgrade("not started: %v", err)
		return retryBackoff
	}
	if !stands {
		return time.Second
	}
	next, err := s.cfg.Upgrader.Install(ctx, UpgradeRequest{Owner: string(a.UID), Target: s.cfg.Name, Generation: a.Generation, SHA256: want.SHA256})
	if err != nil {
		return failed(UpgradeReasonRefused, err)
	}
	s.noteUpgrade("generation %d is staged; the supervisor installs it and restarts the switchlet", a.Generation)
	return s.reportUpgrade(ctx, cur, stateReport(next), s.cfg.UpgradePoll)
}

func (s *Switchlet) alreadyRunning(ctx context.Context, a *api.SwitchArtifact, r api.ArtifactSwitchletStatus) time.Duration {
	r.Phase, r.Reason, r.Final, r.Attempt = api.ArtifactPhaseConfirmed, UpgradeReasonAlreadyRunning, true, 0
	r.Message = "the switch already runs this switchlet; it was not replaced"
	return s.reportUpgrade(ctx, a, r, 0)
}

// releaseStands reads a again: a download takes a while, and the release must
// still stand and be claimed.
func (s *Switchlet) releaseStands(ctx context.Context, a *api.SwitchArtifact) (*api.SwitchArtifact, bool, error) {
	cur, err := s.readArtifact(ctx, a.UID)
	if err != nil {
		return nil, false, err
	}
	claim := cur.Status.Switchlet
	return cur, cur.Generation == a.Generation && s.upgradeWanted(cur) && claim != nil && claim.Generation == a.Generation && claim.Phase == api.ArtifactSwitchletPreparing, nil
}

func stateReport(st *UpgradeState) api.ArtifactSwitchletStatus {
	return api.ArtifactSwitchletStatus{Generation: st.Generation, SHA256: st.SHA256, Phase: st.Phase, Reason: st.Reason, Message: upgradeMessage(st), Attempt: int32(st.Attempt), Final: st.Final}
}

func upgradeMessage(st *UpgradeState) string {
	switch {
	case st.Phase == api.ArtifactPhaseRolledBack && st.Reason == reasonHealthUnverified:
		return "the new switchlet did not stay running; the previous version was restored. It is not installed again for this generation"
	case st.Phase == api.ArtifactPhaseRolledBack && st.Reason == "SwitchletUnproven" && !st.Final:
		return "the new switchlet did not reach kube-apiserver in time; the previous version was restored. It is tried again"
	case st.Phase == api.ArtifactPhaseRolledBack:
		return "the previous version was restored. This generation is not installed again"
	case st.Phase == api.ArtifactPhaseConflict:
		return "the installed files changed while the release was staged; nothing was installed. Find out what changed them, then declare a new generation"
	}
	return ""
}

func (s *Switchlet) upgradeReported(a *api.SwitchArtifact, r api.ArtifactSwitchletStatus) bool {
	r.RunningSHA256, _ = s.cfg.Upgrader.Running()
	return a.Status.Switchlet != nil && reflect.DeepEqual(*a.Status.Switchlet, r)
}

// reportUpgrade writes r if a does not show it yet, and returns after, or
// retryBackoff when the write failed.
func (s *Switchlet) reportUpgrade(ctx context.Context, a *api.SwitchArtifact, r api.ArtifactSwitchletStatus, after time.Duration) time.Duration {
	if s.upgradeReported(a, r) {
		return after
	}
	if err := s.writeUpgrade(ctx, a.UID, &r, nil, nil); err != nil {
		s.noteUpgrade("writing the SwitchArtifact status: %v", err)
		return retryBackoff
	}
	return after
}

// patchUpgrade writes the claim of a release: only if it still stands.
func (s *Switchlet) patchUpgrade(ctx context.Context, a *api.SwitchArtifact, r api.ArtifactSwitchletStatus) error {
	return s.writeUpgrade(ctx, a.UID, &r, nil, func(cur *api.SwitchArtifact) error {
		if cur.Generation != a.Generation || !s.upgradeWanted(cur) {
			return errors.New("the SwitchArtifact was changed or withdrawn")
		}
		if done := cur.Status.Switchlet; done != nil && done.Generation == a.Generation && done.Final {
			return errors.New("the generation has ended already")
		}
		return nil
	})
}

func (s *Switchlet) readArtifact(ctx context.Context, uid types.UID) (*api.SwitchArtifact, error) {
	ctx, cancel := context.WithTimeout(ctx, s.cfg.RequestTimeout)
	defer cancel()
	cur := &api.SwitchArtifact{}
	if err := s.clients.switchConfigs.Get().Namespace(s.cfg.Namespace).Resource("switchartifacts").Name(s.cfg.Name).Do(ctx).Into(cur); err != nil {
		s.upgradeRefused(err)
		return nil, err
	}
	if cur.UID != uid {
		return nil, fmt.Errorf("SwitchArtifact %s/%s was replaced", s.cfg.Namespace, s.cfg.Name)
	}
	return cur, nil
}

// writeUpgrade writes status.switchlet and status.watchdog, or the one that is
// not nil, of the SwitchArtifact with uid. Like patchStatus it reads the object
// first and names its resourceVersion, so that neither a replaced object nor one that check did not see is written.
func (s *Switchlet) writeUpgrade(ctx context.Context, uid types.UID, r *api.ArtifactSwitchletStatus, w *api.ArtifactWatchdogStatus, check func(*api.SwitchArtifact) error) error {
	// A merge patch keeps what it does not name: every field is named.
	status := map[string]any{}
	if r != nil {
		running, _ := s.cfg.Upgrader.Running()
		status["switchlet"] = map[string]any{"generation": r.Generation, "sha256": r.SHA256, "phase": r.Phase, "reason": r.Reason, "message": r.Message, "attempt": r.Attempt, "final": r.Final, "runningSHA256": running}
	}
	if w != nil {
		status["watchdog"] = map[string]any{"generation": w.Generation, "sha256": w.SHA256, "phase": w.Phase, "reason": w.Reason, "message": w.Message, "final": w.Final, "installedSHA256": w.InstalledSHA256}
	}
	for attempt := 1; ; attempt++ {
		cur, err := s.readArtifact(ctx, uid)
		if err != nil {
			return err
		}
		if check != nil {
			if err := check(cur); err != nil {
				return err
			}
		}
		body, err := json.Marshal(map[string]any{"metadata": map[string]any{"uid": uid, "resourceVersion": cur.ResourceVersion}, "status": status})
		if err != nil {
			return err
		}
		write, cancel := context.WithTimeout(ctx, s.cfg.RequestTimeout)
		err = s.clients.switchConfigs.Patch(types.MergePatchType).Namespace(s.cfg.Namespace).Resource("switchartifacts").Name(s.cfg.Name).SubResource("status").Body(body).Do(write).Error()
		cancel()
		if err != nil {
			s.upgradeRefused(err)
		}
		if !apierrors.IsConflict(err) || attempt >= statusWriteAttempts {
			return err
		}
	}
}
