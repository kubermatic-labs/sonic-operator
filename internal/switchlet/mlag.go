// SPDX-License-Identifier: Apache-2.0

package switchlet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
)

const kindMLAG = "MLAG"

// MLAGChecker is the switchlet's side of spec.mlag.mode CheckOnly.
type MLAGChecker interface {
	// CheckMLAG reports whether the switch could take the MLAG request now.
	// It writes nothing. An error means that the check could not run.
	CheckMLAG(ctx context.Context, r *swtypes.NetworkRequest) (MLAGCheck, error)
}

// MLAGCheck is the result of one check.
type MLAGCheck struct {
	// Reason is one of the api.SwitchConfigMLAGReason constants; the section
	// is eligible only with api.SwitchConfigMLAGReasonEligible.
	Reason  string
	Message string
}

// mlagCheckState is what the switchlet remembers of its last check. It is
// lost with a restart, which costs one more check and at most one write.
type mlagCheckState struct {
	key     mlagCheckKey
	at      time.Time
	written *api.SwitchConfigMLAGStatus
}

// mlagCheckKey is what a check belongs to. A new generation is checked at
// once: it may have brought the port channels.
type mlagCheckKey struct {
	uid        types.UID
	generation int64
	checkID    string
}

func mlagModeUnknown(spec *api.SwitchConfigSpec) bool {
	if spec.MLAG == nil {
		return false
	}
	switch spec.MLAG.Mode {
	case "", api.SwitchConfigMLAGCheckOnly, api.SwitchConfigMLAGApply:
		return false
	}
	return true
}

// mlagTarget identifies the MLAG object of a switch.
func mlagTarget(m *api.SwitchConfigMLAG) string { return strconv.FormatUint(uint64(m.DomainID), 10) }

// checkedMLAGClaim returns the claim that the MLAG section would have if it
// were applied, when it is only checked, or "". The switch may hold the claim
// from an earlier release; it is then neither dropped nor extra.
func checkedMLAGClaim(spec *api.SwitchConfigSpec) string {
	if spec.MLAG == nil || spec.MLAG.Mode == api.SwitchConfigMLAGApply {
		return ""
	}
	return swtypes.ClaimID(kindMLAG, OwnerID(kindMLAG, mlagTarget(spec.MLAG)))
}

func mlagSpecOf(m *api.SwitchConfigMLAG, common api.NetworkResourceSpec) *api.SwitchMLAGSpec {
	return &api.SwitchMLAGSpec{
		NetworkResourceSpec: common, DomainID: m.DomainID, PeerSwitchRef: api.NetworkSwitchReference{Name: m.PeerSwitch},
		LocalAddress: m.LocalAddress, PeerAddress: m.PeerAddress, PeerLink: m.PeerLink,
		Members: append([]api.MLAGPortChannel(nil), m.Members...), KeepaliveInterval: m.KeepaliveInterval, SessionTimeout: m.SessionTimeout,
	}
}

// addMLAG adds the MLAG entry of a released section. A section that is only
// checked gives no entry, so it can neither be written nor fail the rest of
// the generation.
func addMLAG(spec *api.SwitchConfigSpec, common api.NetworkResourceSpec, add func(kind, target string, spec any) error) error {
	if spec.MLAG == nil || spec.MLAG.Mode != api.SwitchConfigMLAGApply {
		return nil
	}
	if spec.MLAG.PeerSwitch == "" {
		return errors.New("spec.mlag.mode is Apply without peerSwitch")
	}
	return add(kindMLAG, mlagTarget(spec.MLAG), mlagSpecOf(spec.MLAG, common))
}

// resetTimer sets t to fire after d, or stops it for 0.
func resetTimer(t *time.Timer, d time.Duration) {
	t.Stop()
	if d > 0 {
		t.Reset(d)
	}
}

// syncMLAG runs the check that spec.mlag.mode CheckOnly asks for and reports
// it in status.mlag, which is all it writes. It returns when to look again,
// or 0 when nothing is left to do until the SwitchConfig changes. It is
// separate from Sync: neither the result nor a failure of the check has any
// effect on the generation.
//
// The report is written when its content changes. An eligible one is also
// written every MLAGRefreshInterval, because the manager releases a pair only
// on recent reports; an ineligible one holds however old it is. Checks run at
// most every MLAGCheckInterval for one generation, which bounds the writes of
// a result that changes all the time. All of it ends with the release.
func (s *Switchlet) syncMLAG(ctx context.Context) time.Duration {
	sc := s.current()
	if sc == nil || !SchemaSupported(sc.Spec.SchemaVersion) {
		return 0
	}
	m := sc.Spec.MLAG
	if m == nil {
		if sc.Status.MLAG == nil {
			return 0
		}
		if err := s.writeMLAG(ctx, sc, nil); err != nil {
			return s.cfg.MLAGCheckInterval
		}
		return 0
	}
	if m.Mode == api.SwitchConfigMLAGApply || mlagModeUnknown(&sc.Spec) || m.CheckID == "" {
		return 0
	}
	key, now := mlagCheckKey{sc.UID, sc.Generation, m.CheckID}, s.cfg.Now()
	if since := now.Sub(s.mlag.at); s.mlag.key == key && since >= 0 && since < s.cfg.MLAGCheckInterval {
		return s.cfg.MLAGCheckInterval - since
	}
	last := sc.Status.MLAG
	if s.mlag.key.uid == sc.UID && s.mlag.written != nil {
		// The watch may not have delivered the own write yet.
		last = s.mlag.written
	}
	s.mlag = mlagCheckState{key: key, at: now, written: last}
	check := s.checkMLAG(ctx, sc)
	if ctx.Err() != nil {
		return 0
	}
	report := &api.SwitchConfigMLAGStatus{
		CheckID: m.CheckID, Eligible: check.Reason == api.SwitchConfigMLAGReasonEligible, Reason: check.Reason,
		Message: truncate(check.Message, 1024), CheckedAt: metav1.NewTime(now.Truncate(time.Second)),
	}
	if last != nil && last.CheckID == report.CheckID && last.Eligible == report.Eligible && last.Reason == report.Reason && last.Message == report.Message {
		age := now.Sub(last.CheckedAt.Time)
		if !report.Eligible || (age >= 0 && age < s.cfg.MLAGRefreshInterval) {
			return s.cfg.MLAGCheckInterval
		}
	}
	if s.writeMLAG(ctx, sc, report) == nil {
		s.mlag.written = report
	}
	return s.cfg.MLAGCheckInterval
}

// checkMLAG runs the switchlet's read-only check of sc's section.
func (s *Switchlet) checkMLAG(ctx context.Context, sc *api.SwitchConfig) MLAGCheck {
	failed := func(err error) MLAGCheck {
		return MLAGCheck{Reason: api.SwitchConfigMLAGReasonCheckFailed, Message: "the check could not run: " + err.Error()}
	}
	if s.cfg.MLAGChecker == nil {
		return failed(errors.New("this switchlet cannot check MLAG"))
	}
	m := sc.Spec.MLAG
	raw, err := json.Marshal(mlagSpecOf(m, api.NetworkResourceSpec{SwitchRef: api.NetworkSwitchReference{Name: api.SwitchOfObject(sc)}, ManagementPolicy: api.NetworkManagementPolicyManage}))
	if err != nil {
		return failed(err)
	}
	check, err := s.cfg.MLAGChecker.CheckMLAG(ctx, &swtypes.NetworkRequest{Kind: kindMLAG, OwnerID: OwnerID(kindMLAG, mlagTarget(m)), Spec: raw})
	if err != nil {
		return failed(err)
	}
	if check.Reason == "" {
		return failed(errors.New("no result"))
	}
	return check
}

// writeMLAG writes status.mlag and nothing else; nil removes it.
func (s *Switchlet) writeMLAG(ctx context.Context, sc *api.SwitchConfig, report *api.SwitchConfigMLAGStatus) error {
	var value any
	if report != nil {
		// Every field is sent: a merge patch keeps what it does not name.
		value = map[string]any{"checkID": report.CheckID, "eligible": report.Eligible, "reason": report.Reason, "message": report.Message, "checkedAt": report.CheckedAt}
	}
	err := patchStatus(ctx, s.clients, s.cfg.RequestTimeout, sc.Namespace, sc.Name, sc.UID, map[string]any{"mlag": value})
	switch {
	case err != nil:
		s.cfg.Logf("writing the MLAG check to the SwitchConfig status: %v", err)
	case report == nil:
		s.mlag = mlagCheckState{}
	case report.Eligible:
		s.cfg.Logf("MLAG check %s: eligible", report.CheckID)
	default:
		s.cfg.Logf("MLAG check %s: %s", report.CheckID, fmt.Sprintf("%s: %s", report.Reason, report.Message))
	}
	return err
}
