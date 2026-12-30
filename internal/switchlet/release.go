// SPDX-License-Identifier: Apache-2.0

package switchlet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/switchcommand"
	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
)

// ClaimReleaser is the switchlet's side of configuration that a generation
// dropped and the switch kept.
type ClaimReleaser interface {
	// DroppedClaims returns the claims the switch holds that are not in
	// wanted, sorted. It returns none while the switchlet keeps no ownership
	// record or has lost it.
	DroppedClaims(ctx context.Context, wanted []string) ([]DroppedClaim, error)
	// ReleaseClaims drops the ownership records of r.Claims, all of them or
	// none, and never touches CONFIG_DB. It refuses while a transaction is
	// in flight (switchcommand.ErrTransactionInFlight), for a kind outside
	// the write ceiling (switchcommand.ErrOutsideWriteCeiling), and unless
	// r.Generation is the applied one and every claim is held and not in
	// r.Wanted (switchcommand.ErrNotReleasable). After
	// switchcommand.ErrReleaseUncertain the claims are, or may be, released;
	// after any other error nothing was released, and the error says so.
	ReleaseClaims(ctx context.Context, r ClaimRelease) ([]DroppedClaim, error)
}

// DroppedClaim is a claim the switch holds and its generation does not want.
type DroppedClaim struct {
	Claim string `json:"claim"`
	// Keys are the CONFIG_DB keys its records cover; no fields or values.
	Keys []string `json:"keys"`
	// Reason says why the switch kept it.
	Reason string `json:"-"`
}

// ClaimRelease is one release.
type ClaimRelease struct {
	// SwitchConfigUID and Generation name the generation Wanted is of.
	SwitchConfigUID string
	Generation      int64
	// Wanted are the exact claims of that generation.
	Wanted []string
	Claims []string
}

// blockedDeletes are the deletes the switchlet refused when it applied one
// generation, by claim. They are kept in memory only: after a restart, the
// switchlet's DroppedClaims gives the general reason.
type blockedDeletes struct {
	uid     types.UID
	gen     int64
	reasons map[string]string
	claims  []string
}

// newBlockedDeletes reads the switchlet's list, "<claim>: <reason>" each.
func newBlockedDeletes(sc *api.SwitchConfig, blocked []string) blockedDeletes {
	b := blockedDeletes{uid: sc.UID, gen: sc.Generation, reasons: map[string]string{}}
	for _, s := range blocked {
		claim, reason, _ := strings.Cut(s, ": ")
		b.reasons[claim] = reason
		b.claims = append(b.claims, claim)
	}
	return b
}

// of returns b if it is of sc's generation, or an empty one.
func (b blockedDeletes) of(sc *api.SwitchConfig) blockedDeletes {
	if b.uid != sc.UID || b.gen != sc.Generation {
		return blockedDeletes{}
	}
	return b
}

func (b blockedDeletes) dropped() []DroppedClaim {
	out := make([]DroppedClaim, 0, len(b.claims))
	for _, c := range b.claims {
		out = append(out, DroppedClaim{Claim: c, Reason: b.reasons[c]})
	}
	return out
}

// wantedClaims returns the exact claims of sc's generation. The kind claims,
// which only keep the switchlet from deleting kinds it cannot write,
// are left out: no object of the generation has them.
func (s *Switchlet) wantedClaims(ctx context.Context, sc *api.SwitchConfig) ([]string, error) {
	var secrets *SecretValues
	if keys := ReferencedSecretKeys(&sc.Spec); len(keys) > 0 {
		var err error
		if secrets, err = s.secretValues(ctx, keys); err != nil {
			return nil, err
		}
	}
	d, err := Translate(sc, 0, secrets)
	if err != nil {
		return nil, err
	}
	wanted := make([]string, 0, len(d.Entries))
	for _, e := range d.Entries {
		if e.Network.Kind == swtypes.KindBreakout {
			continue // It has no claim.
		}
		wanted = append(wanted, swtypes.ClaimID(e.Network.Kind, e.Network.OwnerID))
	}
	wanted = append(wanted, heldVLANClaims(&sc.Spec)...)
	wanted = append(wanted, vlanClaimAliases(&sc.Spec)...)
	if c := checkedMLAGClaim(&sc.Spec); c != "" {
		wanted = append(wanted, c)
	}
	return wanted, nil
}

// reportApplied reports sc's generation as applied, and the configuration of
// dropped objects that the switch kept as Configured=False, reason
// DeleteBlocked. What was kept is read from
// the switch's records on every pass, so that the report survives a restart
// and goes once the claims are released.
func (s *Switchlet) reportApplied(ctx context.Context, sc *api.SwitchConfig, st *api.SwitchConfigStatus) time.Duration {
	gen, blocked := sc.Generation, s.blocked.of(sc)
	dropped, after := blocked.dropped(), time.Duration(0)
	if s.cfg.Releaser != nil {
		held, err := s.heldDropped(ctx, sc)
		if err != nil {
			s.cfg.Logf("checking generation %d for configuration of dropped objects: %v; trying again", gen, err)
			after = retryBackoff
			c := meta.FindStatusCondition(st.Conditions, api.SwitchConfigConditionConfigured)
			if len(dropped) == 0 && c != nil && c.Reason == ReasonDeleteBlocked && c.ObservedGeneration == gen {
				// Known from an earlier pass: not taken back unchecked.
				return after
			}
		} else {
			dropped = held
			for i, d := range dropped {
				if r := blocked.reasons[d.Claim]; r != "" {
					dropped[i].Reason = r
				}
			}
		}
	}
	if len(dropped) == 0 {
		markApplied(st, gen, "")
		return s.write(ctx, sc, st, after)
	}
	st.AttemptedGeneration, st.AppliedGeneration = gen, gen
	setConditions(st, gen, metav1.ConditionTrue, ReasonApplied, appliedMessage(gen), api.SwitchConfigConditionRunning, api.SwitchConfigConditionPersisted)
	setConditions(st, gen, metav1.ConditionFalse, ReasonDeleteBlocked, deleteBlockedMessage(sc.Name, gen, dropped), api.SwitchConfigConditionConfigured)
	return s.write(ctx, sc, st, after)
}

func (s *Switchlet) heldDropped(ctx context.Context, sc *api.SwitchConfig) ([]DroppedClaim, error) {
	wanted, err := s.wantedClaims(ctx, sc)
	if err != nil {
		return nil, err
	}
	return s.cfg.Releaser.DroppedClaims(ctx, wanted)
}

// deleteBlockedMessage names the kept claims, with what identifies them to
// a reader: the first CONFIG_DB keys. What to do comes first, so that a cut
// message still has it.
func deleteBlockedMessage(switchName string, gen int64, dropped []DroppedClaim) string {
	const shown, shownKeys = 5, 3
	var b strings.Builder
	fmt.Fprintf(&b, "Generation %d is applied, but the switch kept the configuration of dropped objects. To leave it on the switch unmanaged: kubectl sonic release %s CLAIM... --yes. Kept claims: ", gen, switchName)
	for i, d := range dropped {
		if i == shown {
			fmt.Fprintf(&b, "; and %d more", len(dropped)-shown)
			break
		}
		if i > 0 {
			b.WriteString("; ")
		}
		b.WriteString(d.Claim)
		if keys := d.Keys; len(keys) > 0 {
			more := ""
			if len(keys) > shownKeys {
				keys, more = keys[:shownKeys], fmt.Sprintf(" and %d more", len(keys)-shownKeys)
			}
			fmt.Fprintf(&b, " (%s%s)", strings.Join(keys, ", "), more)
		}
		if d.Reason != "" {
			b.WriteString(": " + d.Reason)
		}
	}
	return b.String()
}

// heldCommand is what messages call a command that holds back transactions.
func heldCommand(name api.SwitchCommandName) string {
	if name == api.SwitchCommandReboot {
		return "reboot"
	}
	return string(name)
}

// releaseClaims runs a ReleaseClaims request. The caller holds back
// transactions. The generation is compared with kube-apiserver's current one
// first, so that a claim a newer generation wants again is not released on
// the word of an old watch event; the switchlet then checks that the generation
// is the applied one, and every claim.
func (s *Switchlet) releaseClaims(ctx context.Context, req *api.SwitchCommandRequest, out io.Writer) (note string, err error) {
	if s.cfg.Releaser == nil {
		return "", fmt.Errorf("%w: this switchlet cannot release claims", switchcommand.ErrNotSupported)
	}
	sc := s.current()
	if sc == nil {
		return "", fmt.Errorf("%w: the switch sees no SwitchConfig %s/%s, so it cannot tell which claims are still wanted; nothing was released", switchcommand.ErrNotReleasable, s.cfg.Namespace, s.cfg.ObjectName)
	}
	if err := s.probe(ctx, sc); err != nil {
		return "", fmt.Errorf("%w: %w; nothing was released. Issue it again once the switch applied the current generation", switchcommand.ErrNotReleasable, err)
	}
	wanted, err := s.wantedClaims(ctx, sc)
	if err != nil {
		return "", fmt.Errorf("%w: the claims of generation %d cannot be derived: %w; nothing was released", switchcommand.ErrNotReleasable, sc.Generation, err)
	}
	released, err := s.cfg.Releaser.ReleaseClaims(ctx, ClaimRelease{SwitchConfigUID: string(sc.UID), Generation: sc.Generation, Wanted: wanted, Claims: req.Claims})
	if errors.Is(err, switchcommand.ErrReleaseUncertain) {
		// Report the SwitchConfig again with what the switch holds now.
		s.poke()
	}
	if err != nil {
		return "", err
	}
	s.cfg.Logf("SwitchCommand %s released the claims %s; their configuration stays on the switch and is no longer the operator's", req.ID, strings.Join(req.Claims, ", "))
	// Report the SwitchConfig again without them.
	s.poke()
	b, err := json.MarshalIndent(map[string]any{"released": released}, "", "  ")
	if err != nil {
		return "", err
	}
	if _, err := out.Write(append(b, '\n')); err != nil {
		return "", err
	}
	note = fmt.Sprintf("released %d claims; CONFIG_DB was not changed: their configuration stays on the switch and is no longer the operator's", len(released))
	var before []string
	for _, c := range released {
		if len(c.Keys) == 0 {
			before = append(before, c.Claim)
		}
	}
	if len(before) > 0 {
		note += fmt.Sprintf(". The switch had no CONFIG_DB keys on record any more for %s: an earlier release may have dropped them", strings.Join(before, ", "))
	}
	return note, nil
}
