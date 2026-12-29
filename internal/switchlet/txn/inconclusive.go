// SPDX-License-Identifier: Apache-2.0

package txn

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// ErrInconclusive marks a generation that was rolled back because it was not
// confirmed in time, while the endpoint that confirms it could not be reached
// with the previous configuration restored either. That says nothing about
// the generation: it is not latched, and the next delivery applies it again,
// at most MaxInconclusive times.
var ErrInconclusive = errors.New("the attempt was inconclusive")

// DefaultMaxInconclusive is how many attempts of one generation may end
// without a confirmation and without a verdict before it is latched as
// failed. Restarts and applies that failed with ErrNotReady count towards it
// too.
const DefaultMaxInconclusive = 3

// DefaultReachableWait is how long after a rollback the engine waits for the
// confirming endpoint to answer. The network can need some time to
// come back once the previous configuration is restored; a generation that
// cut it must not pass for an outage. An endpoint that takes longer is
// bounded by MaxInconclusive.
const DefaultReachableWait = 30 * time.Second

const (
	// reachableTimeout bounds one check, so that one that hangs does not
	// use up the whole wait.
	reachableTimeout = 5 * time.Second
	// reachableInterval is the pause between two checks.
	reachableInterval = time.Second
)

// undecided is a rollback of this process whose generation is judged once
// the previous configuration is restored. It is not journaled: after a
// restart the attempt stays counted and unlatched, which MaxInconclusive
// bounds.
type undecided struct {
	id    string
	cause string
}

// unconfirmed rolls ent back after its synchronous confirmation failed until
// the deadline.
//
// The attempt is counted in the same journal write that records the decision
// to roll back, on the counter of retried, so a crash at any later point
// neither loses nor repeats the count. rollback then judges the generation
// between the last restore and the write that completes the entry.
func (e *Engine) unconfirmed(ctx context.Context, st *state, ent *Entry, cause error) (Report, error) {
	why := "not confirmed before the deadline: " + cause.Error()
	if e.opts.Reachable == nil {
		return rolledBack(ent.Generation, ent.ID, why, e.rollback(ctx, st, why, true))
	}
	n := e.retried(st, ent)
	reason := fmt.Sprintf("not confirmed before the deadline (attempt %d of %d): %v", n, e.opts.MaxInconclusive, cause)
	if n >= e.opts.MaxInconclusive {
		reason += "; the earlier attempts of this generation ended without a verdict, and no more are made"
		return rolledBack(ent.Generation, ent.ID, reason, e.rollback(ctx, st, reason, true))
	}
	e.undecided = undecided{id: ent.ID, cause: why}
	if err := e.rollback(ctx, st, reason, false); err != nil {
		return Report{}, fmt.Errorf("generation %s: %s: rollback incomplete, retrying; writes stay frozen: %w", ent.Generation, reason, err)
	}
	if ent.Latch {
		return rolledBack(ent.Generation, ent.ID, ent.Reason, nil)
	}
	return Report{}, fmt.Errorf("%w: generation %s rolled back: %s; it could not be confirmed with the previous configuration restored either, so the generation is not taken as the cause", ErrInconclusive, ent.Generation, reason)
}

// judge decides, with the previous configuration restored, whether ent caused
// its missing confirmation: if the confirming endpoint answers now, ent is
// latched. Otherwise ent stays counted and unlatched. It does nothing for a
// rollback that unconfirmed did not start in this process.
func (e *Engine) judge(ctx context.Context, ent *Entry) {
	if ent.Latch || e.undecided.id != ent.ID || e.opts.Reachable == nil {
		return
	}
	if err := e.reachable(ctx); err != nil {
		e.opts.Logf("transaction %s for generation %s: inconclusive, not latched: no confirmation is possible with the previous configuration restored either: %v", ent.ID, ent.Generation, err)
		return
	}
	ent.Latch = true
	ent.Reason = e.undecided.cause + "; confirmation is possible again with the previous configuration restored, so the generation is taken as the cause"
}

// reachable checks until the confirming endpoint answers or ReachableWait
// passed, and returns the last error.
func (e *Engine) reachable(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, e.opts.ReachableWait)
	defer cancel()
	for {
		check, done := context.WithTimeout(ctx, reachableTimeout)
		err := e.opts.Reachable(check)
		done()
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(reachableInterval):
		}
	}
}
