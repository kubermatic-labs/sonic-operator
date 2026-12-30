// SPDX-License-Identifier: Apache-2.0
package host

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn"
)

// Claim names the claim of one host kind in the host record.
type Claim struct{ Kind, Owner string }

// Claims returns the claims of the host record.
func (e *Engine) Claims(ctx context.Context) (held []Claim, err error) {
	if err := e.withRecord(ctx, func(r *record) error {
		if r.Management != nil {
			held = append(held, Claim{"Management", r.Management.Owner})
		}
		if r.System != nil {
			held = append(held, Claim{"System", r.System.Owner})
		}
		return nil
	}); err != nil {
		return nil, fmt.Errorf("read the host record: %w", err)
	}
	return held, nil
}

// ReleasableClaims returns the claims of the host record that dropped selects
// and that a transaction can release now. For a claim it cannot release, err
// says why; the others are still returned.
//
// A release needs the restore point of its table group, like every change. The
// restore point is read here once before the transaction, because its
// failure there would refuse the whole generation: a management interface
// without an address, for example, must not hold up the network settings of a
// generation that has no management settings at all.
func (e *Engine) ReleasableClaims(ctx context.Context, dropped func(Claim) bool) (out []Claim, err error) {
	held, err := e.Claims(ctx)
	if err != nil {
		return nil, err
	}
	var failed []error
	for _, c := range held {
		if !dropped(c) {
			continue
		}
		if err := e.releasable(ctx, c); err != nil {
			failed = append(failed, fmt.Errorf("%s: %w", strings.ToLower(c.Kind), err))
			continue
		}
		out = append(out, c)
	}
	return out, errors.Join(failed...)
}

func (e *Engine) releasable(ctx context.Context, c Claim) error {
	n, ok := e.backend.(*Native)
	if !ok || n.WithTransactionLocks == nil {
		return fmt.Errorf("%w: the host backend does not support transactions", ErrNative)
	}
	// The rollback of the generation can need them.
	if err := n.missingPrograms(ctx, c.Kind, nil); err != nil {
		return err
	}
	_, err := (&hostGroup{e: e, n: n, management: c.Kind == "Management"}).Snapshot(ctx)
	return err
}

// ReleaseWithin removes c from the host record inside the switchlet's transaction
// engine, whose plan must list the table group of its kind: a rollback puts the
// claim back from the group's snapshot. The settings stay on the switch and are
// no longer the operator's, so the next EnsureWithin of the kind is a first
// claim (ErrForeign). A claim that the record does not hold for c's owner is
// left alone.
//
// The claimed parts of the system settings (systemClaimsFile) are not touched.
// They count only together with the claim in host.json: a rollback finds them
// as they were, and the next first claim replaces them.
func (e *Engine) ReleaseWithin(ctx context.Context, c Claim) error {
	if !txn.IsWithin(ctx) {
		return ErrTransactionRequired
	}
	n, ok := e.backend.(*Native)
	if !ok {
		return fmt.Errorf("%w: the host backend does not support transactions", ErrNative)
	}
	return e.withExclusiveRecord(ctx, n.transactionLocks, func(_ context.Context, r *record) error {
		if r.Pending != nil {
			return fmt.Errorf("%w: a management change of the host write path is pending", ErrConflict)
		}
		held := (&hostGroup{management: c.Kind == "Management"}).claimOf(r)
		if *held == nil || (*held).Owner != c.Owner {
			return nil
		}
		*held = nil
		return e.save(r)
	})
}
