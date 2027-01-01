// SPDX-License-Identifier: Apache-2.0

package switchlet

import (
	"context"
	"errors"
	"reflect"
	"time"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

// The rollback watchdog of a release (SwitchArtifact spec.watchdog).
//
// It goes first. The switchlet claims the generation in status.switchlet, as
// for its own replacement, and the claim stays while the supervisor replaces the
// watchdog. Only when that is confirmed does the switchlet request its own
// release. If it fails, the generation ends there, for both programs.

// Reasons of status.switchlet and status.watchdog about the watchdog.
const (
	// UpgradeReasonWatchdog: the switchlet waits, its watchdog goes first.
	UpgradeReasonWatchdog = "WaitingForWatchdog"
	// UpgradeReasonWatchdogFailed: the watchdog was not replaced, so the
	// switchlet was not either.
	UpgradeReasonWatchdogFailed = "WatchdogFailed"
	// UpgradeReasonAlreadyInstalled: the declared watchdog was there.
	UpgradeReasonAlreadyInstalled = "AlreadyInstalled"
	// WatchdogOtherImage is the supervisor's: the upgrade began in another SONiC
	// image, may have installed something there, and only that one can end it. The
	// detail names it.
	WatchdogOtherImage = "OtherImage"
)

// Phases of the supervisor's journal.
const (
	watchdogStaged  = "Staged"
	watchdogProving = "Proving"
)

// WatchdogState is the last upgrade of the rollback watchdog in the supervisor's
// journal.
type WatchdogState struct {
	// Enabled says that the supervisor accepts requests.
	Enabled bool
	// Installed is the digest of the installed watchdog.
	Installed  string
	Owner      string
	Generation int64
	SHA256     string
	Phase      string
	Reason     string
	Detail     string
	// Settled: nothing is in flight. Final: the generation is confirmed or not
	// installed (again).
	Settled, Final bool
}

func (w *WatchdogState) of(a *api.SwitchArtifact, gen int64) bool {
	return w.Owner == string(a.UID) && w.Generation == gen
}

// syncWatchdogState reads the state, and reports the capability with it.
func (s *Switchlet) syncWatchdogState(ctx context.Context) (*WatchdogState, error) {
	wd, err := s.cfg.Upgrader.WatchdogState(ctx)
	enabled := err == nil && wd.Enabled
	if s.upgrades.watchdog.Swap(enabled) != enabled {
		s.poke()
	}
	return wd, err
}

func watchdogMessage(wd *WatchdogState) string {
	if wd.Reason == WatchdogOtherImage {
		return truncate("the switch runs another SONiC image than the one in which this upgrade began, and the new watchdog may be installed there. Nothing is installed here, and no configuration is applied until the upgrade has ended ("+wd.Detail+")", 1024)
	}
	message := ""
	switch wd.Phase {
	case watchdogStaged, "Rehearsed":
		message = "nothing is installed yet; the switch waits until no SwitchConfig transaction is in flight"
	case watchdogProving:
		message = "installed; it must make three good passes"
	case "RollingBack":
		message = "the previous version is being restored"
	case api.ArtifactPhaseConflict:
		message = "the installed file changed while the release was staged; nothing was installed. Find out what changed it, then declare a new generation"
	case api.ArtifactPhaseRolledBack:
		message = map[string]string{
			"NotStarted":           "nothing was installed; it is tried again",
			"RehearsalFailed":      "the new version could not roll back a prepared configuration on this switch; nothing was installed",
			"RehearsalInterrupted": "the switch or the supervisor went down during the rehearsal; nothing was installed",
			"RestoredUnproven":     "the previous version was restored, but does not work either. The switch applies no configuration until it does; see journalctl -u sonic-operator-host-recovery.service",
		}[wd.Reason]
		if message == "" {
			message = "the new version did not make three good passes; the previous one was restored"
		}
		if wd.Final {
			message += ". It is not installed again for this generation"
		}
	}
	if wd.Detail != "" {
		message += " (" + wd.Detail + ")"
	}
	return truncate(message, 1024)
}

func watchdogReport(wd *WatchdogState) *api.ArtifactWatchdogStatus {
	return &api.ArtifactWatchdogStatus{Generation: wd.Generation, SHA256: wd.SHA256, Phase: wd.Phase, Reason: wd.Reason, Message: watchdogMessage(wd), Final: wd.Final, InstalledSHA256: wd.Installed}
}

// waitForWatchdog is the claim of generation gen while its watchdog is replaced.
func waitForWatchdog(a *api.SwitchArtifact, gen int64, message string) api.ArtifactSwitchletStatus {
	r := api.ArtifactSwitchletStatus{Generation: gen, SHA256: reportedSHA(a, gen), Phase: api.ArtifactSwitchletPreparing, Reason: UpgradeReasonWatchdog, Message: truncate(message, 1024), Attempt: 1}
	if cur := a.Status.Switchlet; cur != nil && cur.Generation == gen {
		r.Attempt = cur.Attempt
	}
	return r
}

// watchdogVerdict says what is left to do for the watchdog that a declares. A
// report without a phase means that it has to be requested.
func watchdogVerdict(a *api.SwitchArtifact, wd *WatchdogState) (report *api.ArtifactWatchdogStatus) {
	want := a.Spec.Watchdog
	if wd.of(a, a.Generation) && wd.Final {
		return watchdogReport(wd)
	}
	if cur := a.Status.Watchdog; cur != nil && cur.Generation == a.Generation && cur.Final && (cur.Phase != api.ArtifactPhaseConfirmed || wd.Installed == want.SHA256) {
		// Decided before, by a switch that lost its journal since. One that was
		// confirmed and is not installed any more, for example because another
		// SONiC image runs now, is requested again: the switchlet needs it.
		report = cur.DeepCopy()
		report.InstalledSHA256 = wd.Installed
		return report
	}
	report = &api.ArtifactWatchdogStatus{Generation: a.Generation, SHA256: want.SHA256, InstalledSHA256: wd.Installed}
	if wd.Installed == want.SHA256 {
		report.Phase, report.Reason, report.Final = api.ArtifactPhaseConfirmed, UpgradeReasonAlreadyInstalled, true
		report.Message = "the declared rollback watchdog is installed already; nothing was replaced"
	}
	return report
}

// syncWatchdog brings the watchdog of a, whose generation is claimed, to its end.
// done says that the switchlet may go on now; otherwise the pass ends with after.
func (s *Switchlet) syncWatchdog(ctx context.Context, a *api.SwitchArtifact, wd *WatchdogState, wdErr error) (done bool, after time.Duration) {
	gen, want := a.Generation, a.Spec.Watchdog
	report := &api.ArtifactWatchdogStatus{Generation: gen, SHA256: want.SHA256, Phase: api.ArtifactSwitchletPreparing}
	failed := func(reason string, err error) (bool, time.Duration) {
		s.noteUpgrade("the rollback watchdog of generation %d is not replaced yet: %v", gen, err)
		report.Reason, report.Message = reason, truncate(err.Error(), 1024)
		_ = s.reportBoth(ctx, a, waitForWatchdog(a, gen, "the rollback watchdog goes first, and is not replaced yet: "+err.Error()), report, 0)
		return false, retryBackoff
	}
	if wdErr != nil {
		return failed(UpgradeReasonRefused, wdErr)
	}
	report.InstalledSHA256 = wd.Installed
	if !wd.Settled {
		report.Reason, report.Message = UpgradeReasonWaiting, "an upgrade of the watchdog for another SwitchArtifact is still in flight on the switch"
		if wd.Reason == WatchdogOtherImage {
			report.Message += " (" + wd.Detail + ")"
		}
		return false, s.reportBoth(ctx, a, waitForWatchdog(a, gen, report.Message), report, s.cfg.UpgradePoll)
	}
	verdict := watchdogVerdict(a, wd)
	switch {
	case verdict.Phase == api.ArtifactPhaseConfirmed:
		if s.watchdogReported(a, verdict) {
			return true, 0
		}
		// Reported first: the manager calls the generation Ready only with it.
		if s.reportBoth(ctx, a, waitForWatchdog(a, gen, "the rollback watchdog is installed; the switchlet is next"), verdict, 0) != 0 {
			return false, retryBackoff
		}
		a.Status.Watchdog = verdict
		return true, 0
	case verdict.Phase != "":
		// Final, so it must not end a release that was withdrawn meanwhile: that
		// one is reported as withdrawn (withdrawUpgrade).
		if _, stands, err := s.releaseStands(ctx, a); err != nil {
			s.noteUpgrade("the end of the rollback watchdog is not reported yet: %v", err)
			return false, retryBackoff
		} else if !stands {
			return false, time.Second
		}
		return false, s.reportBoth(ctx, a, api.ArtifactSwitchletStatus{Generation: gen, SHA256: a.Spec.Switchlet.SHA256, Phase: api.ArtifactPhaseRolledBack, Reason: UpgradeReasonWatchdogFailed, Final: true,
			Message: truncate("the switchlet was not replaced, because the rollback watchdog was not: "+verdict.Message, 1024)}, verdict, 0)
	case !wd.Enabled:
		return failed(UpgradeReasonRefused, errors.New("the artifact supervisor of this switch cannot replace the rollback watchdog; run ZTP again to install a newer one"))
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
		return false, retryBackoff
	}
	if !stands {
		return false, time.Second
	}
	next, err := s.cfg.Upgrader.InstallWatchdog(ctx, UpgradeRequest{Owner: string(a.UID), Target: s.cfg.Name, Generation: gen, SHA256: want.SHA256})
	if err != nil {
		return failed(UpgradeReasonRefused, err)
	}
	s.noteUpgrade("the rollback watchdog of generation %d is staged; the supervisor rehearses and installs it", gen)
	return false, s.reportWatchdogInFlight(ctx, cur, next)
}

// reportWatchdogInFlight keeps the claim and shows how far the supervisor is.
func (s *Switchlet) reportWatchdogInFlight(ctx context.Context, a *api.SwitchArtifact, wd *WatchdogState) time.Duration {
	message := "the rollback watchdog goes first: " + wd.Phase
	if wd.Reason == WatchdogOtherImage {
		message = "the rollback watchdog goes first: " + watchdogMessage(wd)
	}
	return s.reportBoth(ctx, a, waitForWatchdog(a, wd.Generation, message), watchdogReport(wd), s.cfg.UpgradePoll)
}

// withdrawnWatchdog says what became of the watchdog of the withdrawn generation
// gen, once nothing is in flight: the last report about it, and the message for
// status.switchlet. The report is nil if there is none about gen. known is false
// while the supervisor does not answer and it could have replaced the watchdog.
func withdrawnWatchdog(a *api.SwitchArtifact, gen int64, wd *WatchdogState, wdErr error) (w *api.ArtifactWatchdogStatus, message string, known bool) {
	const nothing = "the release was withdrawn before anything of it was installed"
	if cur := a.Status.Watchdog; cur != nil && cur.Generation == gen {
		w = cur.DeepCopy()
	}
	switch {
	case wdErr != nil && (w == nil || w.Final):
		// Never requested, or ended and reported.
	case wdErr != nil:
		return nil, "", false
	case wd.of(a, gen):
		w = watchdogReport(wd)
		if w.Phase == api.ArtifactPhaseRolledBack && !w.Final {
			w.Message = "nothing was installed, and the release was withdrawn"
		}
	case w == nil || w.Final:
	case w.Phase == api.ArtifactSwitchletPreparing:
		w.Phase, w.Reason, w.Message = api.ArtifactSwitchletWithdrawn, "", nothing
	default:
		// The switch lost its journal in the middle.
		w.Phase, w.Reason = api.ArtifactSwitchletWithdrawn, ""
		w.Message = "the switch has no record of this upgrade any more; installedSHA256 is the watchdog that is installed now"
		w.InstalledSHA256 = wd.Installed
		return w, "the release was withdrawn before its switchlet was installed; for its rollback watchdog see status.watchdog", true
	}
	switch {
	case w == nil || w.Phase == api.ArtifactSwitchletWithdrawn:
		message = nothing
	case w.Phase == api.ArtifactPhaseConfirmed && w.Reason == UpgradeReasonAlreadyInstalled:
		message = nothing
	case w.Phase == api.ArtifactPhaseConfirmed:
		message = "the release was withdrawn after its rollback watchdog was installed, which stays, and before its switchlet was"
	default:
		message = "the release was withdrawn. Its rollback watchdog is not installed: " + w.Message
	}
	return w, truncate(message, 1024), true
}

func (s *Switchlet) watchdogReported(a *api.SwitchArtifact, w *api.ArtifactWatchdogStatus) bool {
	return reflect.DeepEqual(a.Status.Watchdog, w)
}

// reportBoth writes r and w together, if a does not show them yet.
func (s *Switchlet) reportBoth(ctx context.Context, a *api.SwitchArtifact, r api.ArtifactSwitchletStatus, w *api.ArtifactWatchdogStatus, after time.Duration) time.Duration {
	if s.upgradeReported(a, r) && s.watchdogReported(a, w) {
		return after
	}
	if err := s.writeUpgrade(ctx, a.UID, &r, w, nil); err != nil {
		s.noteUpgrade("writing the SwitchArtifact status: %v", err)
		return retryBackoff
	}
	return after
}

// refreshWatchdog keeps installedSHA256 of an earlier report true, for example
// after ZTP installed another watchdog.
func (s *Switchlet) refreshWatchdog(ctx context.Context, a *api.SwitchArtifact, wd *WatchdogState) {
	cur := a.Status.Watchdog
	if cur == nil || wd.Installed == "" || cur.InstalledSHA256 == wd.Installed {
		return
	}
	next := cur.DeepCopy()
	next.InstalledSHA256 = wd.Installed
	if err := s.writeUpgrade(ctx, a.UID, nil, next, nil); err != nil {
		s.noteUpgrade("writing the SwitchArtifact status: %v", err)
		return
	}
	a.Status.Watchdog = next
}
