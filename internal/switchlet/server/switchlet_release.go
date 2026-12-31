// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/kubermatic-labs/sonic-operator/internal/switchcommand"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/sonic"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn"
	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
)

// networkReleaseBackend is what a release of claims needs from the backend.
type networkReleaseBackend interface {
	// NetworkClaimKeys returns the claims of the network journal, each with
	// the CONFIG_DB keys its records cover.
	NetworkClaimKeys(ctx context.Context) (map[string][]string, error)
	// ReleaseNetworkClaims drops the records of claims, all or none, and
	// returns what they covered. It never touches CONFIG_DB.
	ReleaseNetworkClaims(ctx context.Context, claims []string) (map[string][]string, error)
}

var (
	_ networkReleaseBackend   = (*sonic.SonicBackend)(nil)
	_ switchlet.ClaimReleaser = (*switchletApplier)(nil)
)

// releasableKind reports whether records of kind belong to SwitchConfig
// generations and may be released. FRRMigration records belong to the
// migration's own journal and recovery, and host kinds have no records.
func releasableKind(kind string) bool {
	return swtypes.SwitchConfigDeliveredKind(kind) && !swtypes.HostKind(kind)
}

// DroppedClaims implements switchlet.ClaimReleaser over the network journal
// and the ownership record: a release that was cut off between the two is
// still seen, and so is a record of the journal that the ownership record
// lost. Kinds the generation keeps with a kind claim (such as MLAG and EVPN)
// are included; ports are not.
func (a *switchletApplier) DroppedClaims(ctx context.Context, wanted []string) ([]switchlet.DroppedClaim, error) {
	backend, ok := a.server.SwitchBackend.(networkReleaseBackend)
	if !ok || a.server.ownership == nil {
		return nil, nil
	}
	record, err := a.server.ownership.load()
	if err != nil || record == nil {
		// Reported as OwnershipUnknown.
		return nil, nil
	}
	held, err := backend.NetworkClaimKeys(ctx)
	if err != nil {
		return nil, err
	}
	recorded := map[string]bool{}
	for _, c := range record.Claims {
		recorded[c] = true
		if _, ok := held[c]; !ok {
			held[c] = nil
		}
	}
	for _, c := range wanted {
		delete(held, c)
	}
	var out []switchlet.DroppedClaim
	for _, claim := range slices.Sorted(maps.Keys(held)) {
		kind, _, _ := strings.Cut(claim, "/")
		if !releasableKind(kind) || kind == "Port" {
			// A port is never deleted: a dropped one stays as foreign
			// configuration, and no delete was blocked.
			continue
		}
		d := switchlet.DroppedClaim{Claim: claim, Keys: held[claim]}
		switch {
		case !sonic.NetworkKindDeleted(kind):
			d.Reason = fmt.Sprintf("%s configuration is not deleted by the switch", kind)
		case !recorded[claim]:
			d.Reason = "the ownership record does not list it, so the switch does not delete it"
		case !a.server.writes.AllowsNetworkKind(kind):
			d.Reason = fmt.Sprintf("outside the local write ceiling (%s)", a.server.writes)
		default:
			d.Reason = "its delete was blocked; the switch tries again with the next generation"
		}
		out = append(out, d)
	}
	return out, nil
}

// ReleaseClaims implements switchlet.ClaimReleaser. The transaction engine's
// lock is held throughout, so no transaction snapshots the records while
// they change. The network journal goes first: if the ownership record cannot
// be written after it, the claim is still reported and the release can be
// repeated, and a later generation that finds no journal record for it has
// nothing to delete.
//
// Both files are replaced by a rename whose sync can fail, so an error can come
// after the release took effect (switchcommand.ErrReleaseUncertain). Both are
// synced before anything is checked: a repeated release reports what is durable.
func (a *switchletApplier) ReleaseClaims(ctx context.Context, r switchlet.ClaimRelease) ([]switchlet.DroppedClaim, error) {
	s := a.server
	backend, ok := s.SwitchBackend.(networkReleaseBackend)
	if !ok || s.transactions == nil {
		return nil, fmt.Errorf("%w: the switchlet keeps no claims to release", switchcommand.ErrNotSupported)
	}
	if s.ownership == nil {
		return nil, fmt.Errorf("%w: the switchlet keeps no ownership record (--switchconfig-ownership-file), so it deletes nothing and there is nothing to release", switchcommand.ErrNotReleasable)
	}
	if len(r.Claims) == 0 {
		return nil, fmt.Errorf("%w: no claims", switchcommand.ErrNotReleasable)
	}
	var out []switchlet.DroppedClaim
	idle := false
	err := s.transactions.WhileIdle(ctx, func(st txn.Status) error {
		idle = true
		record, err := s.ownership.load()
		if err != nil || record == nil {
			return fmt.Errorf("%w: the switch lost its record of owned configuration (OwnershipUnknown); confirm the claims of the applied generation first. Nothing was released", switchcommand.ErrNotReleasable)
		}
		if st.Applied == nil || st.Applied.UID != r.SwitchConfigUID || st.Applied.Number != r.Generation ||
			record.SwitchConfigUID != r.SwitchConfigUID || record.Generation != r.Generation {
			return fmt.Errorf("%w: generation %d, the current one, is not the generation the switch applied and recorded last; nothing was released. Issue it again once that generation is applied", switchcommand.ErrNotReleasable, r.Generation)
		}
		// An earlier release may have replaced the files without syncing them.
		if err := s.ownership.sync(); err != nil {
			return notReleased("the switch cannot sync its ownership record to disk", err)
		}
		held, err := backend.NetworkClaimKeys(ctx)
		if err != nil {
			return notReleased("the switch cannot read its network journal or sync it to disk", err)
		}
		if err := s.checkReleasable(r, record, held); err != nil {
			return err
		}
		released, err := backend.ReleaseNetworkClaims(ctx, r.Claims)
		if errors.Is(err, sonic.ErrReleaseRefused) {
			return fmt.Errorf("%w: %w; nothing was released", switchcommand.ErrNotReleasable, err)
		}
		if errors.Is(err, sonic.ErrReleaseUncertain) {
			return fmt.Errorf("%w: %w", switchcommand.ErrReleaseUncertain, err)
		}
		if err != nil {
			return notReleased("the switch could not drop its records", err)
		}
		next := *record
		next.Claims = slices.DeleteFunc(slices.Clone(record.Claims), func(c string) bool { return slices.Contains(r.Claims, c) })
		if len(next.Claims) < len(record.Claims) {
			if err := s.ownership.save(&next); err != nil {
				return ownershipSaveError(s.ownership, record, &next, err)
			}
		}
		for _, claim := range r.Claims {
			keys := released[claim]
			if keys == nil {
				keys = []string{}
			}
			out = append(out, switchlet.DroppedClaim{Claim: claim, Keys: keys})
		}
		return nil
	})
	if errors.Is(err, txn.ErrPending) || errors.Is(err, txn.ErrNotRecovered) {
		return nil, fmt.Errorf("%w: %w; nothing was released. Issue it again once the generation is confirmed or rolled back", switchcommand.ErrTransactionInFlight, err)
	}
	if err != nil && !idle {
		return nil, notReleased("the switch cannot tell whether a transaction runs", err)
	}
	if err != nil {
		return nil, err
	}
	return out, nil
}

// checkReleasable refuses r unless every claim is held, in the network journal
// or in the ownership record, not wanted, and of a kind the switch may write.
func (s *proxyServer) checkReleasable(r switchlet.ClaimRelease, record *ownershipRecord, held map[string][]string) error {
	var absent []string
	for _, claim := range r.Claims {
		kind, owner, _ := strings.Cut(claim, "/")
		_, inJournal := held[claim]
		switch {
		case owner == "" || owner == "*" || !releasableKind(kind):
			return fmt.Errorf("%w: %s is not a claim that can be released; nothing was released", switchcommand.ErrNotReleasable, claim)
		case slices.Contains(r.Wanted, claim):
			return fmt.Errorf("%w: generation %d still wants %s; nothing was released. Remove its object first", switchcommand.ErrNotReleasable, r.Generation, claim)
		case !inJournal && !slices.Contains(record.Claims, claim):
			absent = append(absent, claim)
		case !s.writes.AllowsNetworkKind(kind):
			return fmt.Errorf("%w (%s): %s; nothing was released", switchcommand.ErrOutsideWriteCeiling, s.writes, claim)
		}
	}
	if len(absent) > 0 {
		others := ""
		if len(absent) < len(r.Claims) {
			others = " To release the other claims, issue the release for them alone."
		}
		return fmt.Errorf("%w: the switch does not hold %s: released already, or never held. This command released nothing.%s The SwitchConfig's Configured condition and kubectl sonic diff name the claims it holds", switchcommand.ErrNotReleasable, strings.Join(absent, ", "), others)
	}
	return nil
}

// notReleased is the error of a release that failed before it changed anything.
func notReleased(what string, err error) error {
	return fmt.Errorf("%s (%w), so this command released nothing. Fix the cause and issue the release again: repeating it is safe", what, err)
}

// ownershipSaveError says what a release left when the network journal no
// longer has its claims and saving next over before failed with err.
func ownershipSaveError(store *ownershipStore, before, next *ownershipRecord, err error) error {
	const released = "the claims are released, so the operator no longer changes or deletes their configuration"
	const repeat = "CONFIG_DB was not changed. Check the switch's storage and issue the release again: repeating it is safe"
	now, readErr := store.load()
	switch {
	case readErr == nil && reflect.DeepEqual(now, next):
		return fmt.Errorf("%w: %s, but the ownership record could not be synced to disk (%w), so after a power loss the SwitchConfig may name the claims again. %s. If the switch then says that it does not hold a claim, that claim is released", switchcommand.ErrReleaseUncertain, released, err, repeat)
	case readErr == nil && reflect.DeepEqual(now, before):
		return fmt.Errorf("%w: %s, but the ownership record still lists them, because writing it failed (%w), so the SwitchConfig goes on naming them. %s", switchcommand.ErrReleaseUncertain, released, err, repeat)
	case readErr == nil:
		readErr = errors.New("it is missing or holds something else")
	}
	return fmt.Errorf("%w: %s, but writing the ownership record failed (%w) and it cannot be read back (%w). %s. If the switch then reports OwnershipUnknown, confirm the claims of the applied generation first", switchcommand.ErrReleaseUncertain, released, err, readErr, repeat)
}
