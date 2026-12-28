// SPDX-License-Identifier: Apache-2.0

package switchlet

import (
	"context"
	"errors"
	"fmt"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/switchcommand"
)

// The switch's part in Switch spec.paused.
//
// The manager carries the pause in annotations of the SwitchConfig. While they
// are set, the switchlet starts nothing that changes the switch: no
// generation, no SwitchCommand that writes and no switchlet release. Each is
// checked against kube-apiserver before it starts, so a pause holds it whether
// the watch showed the pause or not.
//
// What has started is finished: a transaction is confirmed or rolled back by
// the engine and the rollback watchdog, neither of which reads the pause, and
// an upgrade is finished by the artifact supervisor.
//
// Nothing about the pause is kept on the switch. Without kube-apiserver the
// switchlet starts nothing anyway: a generation, a command and a release all
// need a read or a write first. That holds after a restart too, when the
// switchlet knows neither the pause nor a SwitchConfig.

var (
	errSwitchPaused = errors.New("the switch is paused by spec.paused of its Switch")
	errPauseUnknown = errors.New("the switch cannot tell whether it is paused")
	// errPauseUnread marks a read that is to be tried again.
	errPauseUnread = errors.New("kube-apiserver could not be asked whether the switch is paused")
)

// pauseRecheck is how often a held generation is looked at again. The resume
// also wakes the switchlet through its watch.
const pauseRecheck = 30 * time.Second

// pausedBy returns the refusal (errSwitchPaused) of a write while sc says that
// the switch is paused, or nil.
func pausedBy(sc *api.SwitchConfig) error {
	if !api.SwitchConfigPaused(sc) {
		return nil
	}
	if why := sc.Annotations[api.SwitchConfigAnnotationPauseReason]; why != "" {
		return fmt.Errorf("%w (pauseReason: %q)", errSwitchPaused, truncate(why, 256))
	}
	return errSwitchPaused
}

// checkPause reads the switch's SwitchConfig and returns errSwitchPaused while
// the switch is paused, errPauseUnknown when there is no SwitchConfig (the
// compiler writes none for a switch that was created paused), or
// errPauseUnread.
func (s *Switchlet) checkPause(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, s.cfg.RequestTimeout)
	defer cancel()
	sc := &api.SwitchConfig{}
	err := s.clients.switchConfigs.Get().Namespace(s.cfg.Namespace).Resource("switchconfigs").Name(s.cfg.ObjectName).Do(ctx).Into(sc)
	switch {
	case apierrors.IsNotFound(err):
		return fmt.Errorf("%w: it has no SwitchConfig %s/%s. See the conditions Paused and Compiled of its Switch", errPauseUnknown, s.cfg.Namespace, s.cfg.ObjectName)
	case err != nil:
		s.refused(err)
		return fmt.Errorf("%w: read SwitchConfig %s/%s: %w", errPauseUnread, s.cfg.Namespace, s.cfg.ObjectName, err)
	}
	return pausedBy(sc)
}

// pauseRefuses returns why a command that changes the switch does not run now,
// with its reason: the switch is paused, or cannot tell. It asks
// kube-apiserver, because the watch may not show a pause yet that was set
// before the request was issued.
func (s *Switchlet) pauseRefuses(ctx context.Context, def switchcommand.Definition) (reason string, err error) {
	if def.Writes == "" {
		return "", nil
	}
	if err := s.checkPause(ctx); err != nil {
		return refusalReason(err), fmt.Errorf("%w; the %s did not run, and it does not run later. Issue it again once the switch is not paused", err, heldCommand(def.Name))
	}
	return "", nil
}

// admitUnlessPaused is admitCommand with a second look at the pause for a
// destructive request: reading the clocks for its admission takes a while.
func (s *Switchlet) admitUnlessPaused(ctx context.Context, cmd *api.SwitchCommand, now time.Time) (def switchcommand.Definition, verified time.Time, reason string, err error) {
	def, verified, reason, err = s.admitCommand(ctx, cmd, now)
	if err == nil && def.Once {
		reason, err = s.pauseRefuses(ctx, def)
	}
	return def, verified, reason, err
}

// claimsUnlessPaused returns the claims of the switch for a generation that is
// to be started, or errSwitchPaused.
func (s *Switchlet) claimsUnlessPaused(ctx context.Context, sc *api.SwitchConfig) ([]string, error) {
	if err := pausedBy(sc); err != nil {
		return nil, err
	}
	claims, err := s.cfg.Applier.Claims(ctx)
	if err != nil {
		return nil, fmt.Errorf("reading the switch's claims: %w", err)
	}
	return claims, nil
}

// notStarted ends a pass that did not start the generation of sc because of
// err. A pause is reported; any other error is retried. notApplied is that of
// Sync.
func (s *Switchlet) notStarted(ctx context.Context, sc *api.SwitchConfig, st *api.SwitchConfigStatus, err error, notApplied func(reason, message string)) time.Duration {
	paused := errors.Is(err, errSwitchPaused)
	if paused {
		notApplied(ReasonSwitchPaused, err.Error()+"; the switchlet applies the SwitchConfig as it is after the resume")
	}
	if !paused || !equality.Semantic.DeepEqual(&sc.Status, st) {
		s.cfg.Logf("not applying generation %d: %v; keeping the last applied configuration", sc.Generation, err)
	}
	if !paused {
		return retryBackoff
	}
	return s.write(ctx, sc, st, pauseRecheck)
}
