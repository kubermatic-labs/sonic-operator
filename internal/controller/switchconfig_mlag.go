// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	switchutil "github.com/kubermatic-labs/sonic-operator/internal/switch_util"
)

// The release of MLAG to switchlets.
//
// A switchlet reads only its own objects, so it cannot compare itself with
// its peer. The compiler does, and releases spec.mlag in steps:
//
//  1. The pair is compared (mlagPair). Without a match neither SwitchConfig
//     gets the section.
//  2. Both get it with mode CheckOnly. Each switchlet checks its own side and
//     reports in status.mlag; nothing is written on the switch.
//  3. Once both reports are eligible, recent, of the current checkID and from
//     connected switchlets, the first switch by name gets mode Apply, and the
//     second after the first applied and confirmed it.
//
// A released section is only ever replaced by the check of a changed pair,
// and removed with its SwitchMLAG. Everything is decided from the API
// objects; what they do not say otherwise is in switchConfigMLAGAnnotation.

const (
	compiledReasonMLAGMismatch    = "MLAGPairMismatch"
	compiledReasonMLAGPending     = "MLAGCheckPending"
	compiledReasonMLAGNotEligible = "MLAGNotEligible"
	compiledReasonMLAGWaiting     = "MLAGWaitingForPeer"
	compiledReasonMLAGRolledBack  = "MLAGReleaseRolledBack"

	// switchConfigMLAGAnnotation on a SwitchConfig holds an mlagRecord. Only
	// the compiler writes it: a switch may write only the status.
	switchConfigMLAGAnnotation = "sonic.k8c.io/mlag-release"

	// mlagReportMaxAge is how old an eligible report may be when a section is
	// released on it. A switchlet refreshes it every 2 minutes.
	mlagReportMaxAge = 5 * time.Minute
	// mlagReportSkew is how far a report may lie in the manager's future.
	mlagReportSkew = time.Minute
	// mlagReleaseRetry looks again at a pair that waits. Every change it
	// waits for is watched as well.
	mlagReleaseRetry = time.Minute
)

// mlagRecord is what the compiler must remember about the MLAG of a switch.
type mlagRecord struct {
	// ProvisioningGeneration is the Switch's spec.provisioningGeneration that
	// the record and the SwitchConfig's section are for. After a change the
	// switch may have been reinstalled: it is then checked like a new one,
	// because a section applied together with the port channels it needs would
	// roll the whole first generation back.
	ProvisioningGeneration int64 `json:"provisioningGeneration"`
	// CheckedAfter is when ProvisioningGeneration changed: earlier reports are
	// of the switch before it.
	CheckedAfter *metav1.Time `json:"checkedAfter,omitempty"`
	// Applied is the last released section that the switch applied and
	// confirmed. The switch keeps it while a changed pair is checked.
	Applied *api.SwitchConfigMLAG `json:"applied,omitempty"`
	// FailedCheckID is the pair whose release the switch rolled back, and
	// Failure what it reported. The section is then only checked again, so
	// that it does not fail every other change of the switch, and is not
	// released again until the pair changes or its SwitchMLAG is replaced.
	FailedCheckID string `json:"failedCheckID,omitempty"`
	Failure       string `json:"failure,omitempty"`
}

// mlagRelease is the outcome of releaseMLAG.
type mlagRelease struct {
	annotation string
	waiting    bool
}

func (m mlagRelease) annotate(sc *api.SwitchConfig) { setMLAGAnnotation(sc, m.annotation) }

// requeue returns after, or earlier while the pair waits.
func (m mlagRelease) requeue(after time.Duration) time.Duration {
	if m.waiting {
		return min(after, mlagReleaseRetry)
	}
	return after
}

func setMLAGAnnotation(sc *api.SwitchConfig, value string) {
	if value == "" {
		delete(sc.Annotations, switchConfigMLAGAnnotation)
		return
	}
	if sc.Annotations == nil {
		sc.Annotations = map[string]string{}
	}
	sc.Annotations[switchConfigMLAGAnnotation] = value
}

// mlagSection is the section of a normalized SwitchMLAG spec, as push
// delivery has it: without peerSwitch, mode and checkID.
func mlagSection(s *api.SwitchMLAGSpec) *api.SwitchConfigMLAG {
	return &api.SwitchConfigMLAG{
		DomainID: s.DomainID, LocalAddress: s.LocalAddress, PeerAddress: s.PeerAddress, PeerLink: s.PeerLink,
		Members: sortedStrings(s.Members), KeepaliveInterval: s.KeepaliveInterval, SessionTimeout: s.SessionTimeout,
	}
}

// mlagCheckID digests the sections of both switches without mode and checkID.
// It is the same for both sides. Fields added to the section later must be
// omitted when empty, or every released pair would be checked again.
func mlagCheckID(a string, sa *api.SwitchConfigMLAG, b string, sb *api.SwitchConfigMLAG) string {
	type side struct {
		Switch string
		MLAG   api.SwitchConfigMLAG
	}
	sides := []side{{a, *sa}, {b, *sb}}
	for i := range sides {
		sides[i].MLAG.Mode, sides[i].MLAG.CheckID = "", ""
	}
	slices.SortFunc(sides, func(x, y side) int { return strings.Compare(x.Switch, y.Switch) })
	data, err := json.Marshal(sides)
	if err != nil {
		// Only strings and numbers: cannot fail.
		panic(err)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:16])
}

// managedMLAGs returns the SwitchMLAGs of list that want MLAG on the switch
// name.
func managedMLAGs(list []*api.SwitchMLAG, name string) []*api.SwitchMLAG {
	var out []*api.SwitchMLAG
	for _, m := range list {
		if m.Spec.SwitchRef.Name == name && m.DeletionTimestamp.IsZero() && m.Spec.ManagementPolicy == api.NetworkManagementPolicyManage {
			out = append(out, m)
		}
	}
	return out
}

func mlagSources(sources []compileSource) []*api.SwitchMLAG {
	var out []*api.SwitchMLAG
	for _, s := range sources {
		if m, ok := s.Obj.(*api.SwitchMLAG); ok {
			out = append(out, m)
		}
	}
	return out
}

// currentSwitchConfig returns the SwitchConfig of sw, empty if it does not
// exist. For a switchlet switch with MLAG it is read without the cache: the
// decision depends on what the compiler wrote last, and an older copy could
// take a release back.
func (r *SwitchConfigReconciler) currentSwitchConfig(ctx context.Context, sw *api.Switch, sources []compileSource) (*api.SwitchConfig, bool, error) {
	key := client.ObjectKey{Namespace: r.namespace(), Name: sw.Name}
	var reader client.Reader = r.Client
	if switchutil.DeliveredBySwitchlet(sw) && len(mlagSources(sources)) > 0 {
		reader = r.reader()
	}
	sc := &api.SwitchConfig{}
	if err := reader.Get(ctx, key, sc); err != nil {
		if apierrors.IsNotFound(err) {
			return &api.SwitchConfig{}, false, nil
		}
		return nil, false, err
	}
	return sc, true, nil
}

// mlagRecordOf reads the record of a SwitchConfig for the current
// provisioning generation of sw. reset is set when the recorded one is
// another: whatever was released before then says nothing about the switch.
// A SwitchConfig without a usable record is taken as of the current one, so
// that a lost annotation never takes a release back.
func mlagRecordOf(sw *api.Switch, sc *api.SwitchConfig) (record mlagRecord, reset bool) {
	fresh := mlagRecord{ProvisioningGeneration: sw.Spec.ProvisioningGeneration}
	raw := sc.Annotations[switchConfigMLAGAnnotation]
	if raw == "" || json.Unmarshal([]byte(raw), &record) != nil {
		return fresh, false
	}
	if record.ProvisioningGeneration != sw.Spec.ProvisioningGeneration {
		return fresh, true
	}
	return record, false
}

func mlagReleased(sc *api.SwitchConfig) bool {
	return sc.Spec.MLAG != nil && sc.Spec.MLAG.Mode == api.SwitchConfigMLAGApply
}

func currentGenerationApplied(sc *api.SwitchConfig) bool {
	return sc.Generation > 0 && sc.Status.AppliedGeneration == sc.Generation
}

// mlagConfirmed reports whether the switch applied and confirmed the released
// section with checkID.
func mlagConfirmed(sw *api.Switch, sc *api.SwitchConfig, checkID string) bool {
	record, reset := mlagRecordOf(sw, sc)
	if reset || !mlagReleased(sc) || sc.Spec.MLAG.CheckID != checkID {
		return false
	}
	return currentGenerationApplied(sc) || (record.Applied != nil && record.Applied.CheckID == checkID)
}

// mlagReleaseFailed reports whether the switch rolled back the generation
// that released its section. The rollback of a later generation is another
// change's: the section was confirmed before.
func mlagReleaseFailed(sc *api.SwitchConfig, record mlagRecord) bool {
	return mlagReleased(sc) && sc.Generation > 0 && sc.Status.FailedGeneration == sc.Generation && sc.Status.AppliedGeneration != sc.Generation &&
		(record.Applied == nil || record.Applied.CheckID != sc.Spec.MLAG.CheckID)
}

// mlagSide is one switch of a pair with its SwitchConfig.
type mlagSide struct {
	sw *api.Switch
	sc *api.SwitchConfig
}

// problems returns why the side's section with checkID cannot be released on
// its report, and whether that is because the switch reported it as not
// eligible.
func (s mlagSide) problems(checkID string, now time.Time) (out []string, notEligible bool) {
	add := func(format string, args ...any) {
		out = append(out, "Switch "+s.sw.Name+" "+fmt.Sprintf(format, args...))
	}
	if !slices.Contains(mlagCapabilities(s.sc), api.SwitchConfigCapabilityMLAG) {
		add("does not report the capability %s: its switchlet has not reported yet, or must be upgraded", api.SwitchConfigCapabilityMLAG)
		return out, false
	}
	if c := meta.FindStatusCondition(s.sw.Status.Conditions, api.SwitchConditionSwitchletConnected); c == nil || c.Status != metav1.ConditionTrue {
		add("has no connected switchlet (condition %s)", api.SwitchConditionSwitchletConnected)
	}
	m, report := s.sc.Spec.MLAG, s.sc.Status.MLAG
	record, reset := mlagRecordOf(s.sw, s.sc)
	switch {
	case reset || m == nil || m.CheckID != checkID || report == nil || report.CheckID != checkID,
		record.CheckedAfter != nil && !report.CheckedAt.After(record.CheckedAfter.Time):
		add("has not reported its check of this pair yet (status.mlag of its SwitchConfig)")
	case !report.Eligible:
		add("is not eligible: %s: %s", report.Reason, report.Message)
		notEligible = true
	case now.Sub(report.CheckedAt.Time) > mlagReportMaxAge, report.CheckedAt.Sub(now) > mlagReportSkew:
		add("has no recent report: checked at %s by the switch's clock, the manager's says %s. If the switchlet is connected, synchronize the switch's clock (NTP)",
			report.CheckedAt.UTC().Format(time.RFC3339), now.UTC().Format(time.RFC3339))
	}
	return out, notEligible
}

func mlagCapabilities(sc *api.SwitchConfig) []string {
	if sc.Status.Driver == nil {
		return nil
	}
	return sc.Status.Driver.Capabilities
}

// mlagPairing is a compared pair.
type mlagPairing struct {
	// own is the section of the switch with checkID and without mode.
	own  *api.SwitchConfigMLAG
	peer mlagSide
}

// mlagPair compares the SwitchMLAG own of sw, compiled into section, with the
// peer's, as checkMLAGPeer does for push delivery, reading without the cache.
// problem says why the pair does not match; an error says nothing about it.
func (r *SwitchConfigReconciler) mlagPair(ctx context.Context, sw *api.Switch, own *api.SwitchMLAG, section *api.SwitchConfigMLAG) (pair *mlagPairing, problem string, err error) {
	no := func(format string, args ...any) (*mlagPairing, string, error) {
		return nil, fmt.Sprintf(format, args...), nil
	}
	name := own.Spec.PeerSwitchRef.Name
	peerSwitch := &api.Switch{}
	if err := r.reader().Get(ctx, client.ObjectKey{Name: name}, peerSwitch); err != nil {
		if apierrors.IsNotFound(err) {
			return no("the peer Switch %s does not exist", name)
		}
		return nil, "", fmt.Errorf("get MLAG peer Switch %s: %w", name, err)
	}
	switch {
	case !peerSwitch.DeletionTimestamp.IsZero():
		return no("the peer Switch %s is being deleted", name)
	case peerSwitch.UID == "" || peerSwitch.UID == sw.UID:
		return no("the peer Switch %s is not another switch", name)
	case sw.Spec.Management.Host != "" && peerSwitch.Spec.Management.Host != "" && networkEndpoint(peerSwitch) == networkEndpoint(sw):
		return no("the peer Switch %s has the same management endpoint", name)
	case !switchutil.DeliveredBySwitchlet(peerSwitch):
		return no("the peer Switch %s is delivered by push, which cannot take part in the check between switchlets: set spec.configDelivery Switchlet on both switches of the pair", name)
	}
	list := &api.SwitchMLAGList{}
	if err := r.reader().List(ctx, list); err != nil {
		return nil, "", fmt.Errorf("list SwitchMLAGs: %w", err)
	}
	var ofPeer []*api.SwitchMLAG
	for i := range list.Items {
		if list.Items[i].Spec.SwitchRef.Name == name {
			ofPeer = append(ofPeer, &list.Items[i])
		}
	}
	managed := managedMLAGs(ofPeer, name)
	switch {
	case len(ofPeer) == 0:
		return no("the peer Switch %s has no SwitchMLAG", name)
	case len(managed) == 0:
		return no("the SwitchMLAG %s of the peer Switch %s does not have managementPolicy Manage or is being deleted", ofPeer[0].Name, name)
	case len(managed) > 1:
		return no("the peer Switch %s has %d SwitchMLAGs with managementPolicy Manage; a switch can have one", name, len(managed))
	}
	remote := managed[0]
	request, _, err := networkDesired("MLAG", remote)
	if err != nil {
		return no("the SwitchMLAG %s of the peer is invalid: %v", remote.Name, err)
	}
	var spec api.SwitchMLAGSpec
	if err := json.Unmarshal(request.Spec, &spec); err != nil {
		return nil, "", err
	}
	theirs := mlagSection(&spec)
	var diffs []string
	differs := func(bad bool, format string, args ...any) {
		if bad {
			diffs = append(diffs, fmt.Sprintf(format, args...))
		}
	}
	differs(spec.PeerSwitchRef.Name != sw.Name, "its peerSwitchRef is %s, not %s", spec.PeerSwitchRef.Name, sw.Name)
	differs(theirs.DomainID != section.DomainID, "domainID is %d here and %d there", section.DomainID, theirs.DomainID)
	differs(theirs.LocalAddress != section.PeerAddress, "peerAddress is %s here and localAddress %s there", section.PeerAddress, theirs.LocalAddress)
	differs(theirs.PeerAddress != section.LocalAddress, "localAddress is %s here and peerAddress %s there", section.LocalAddress, theirs.PeerAddress)
	differs(theirs.KeepaliveInterval != section.KeepaliveInterval, "keepaliveInterval is %d here and %d there", section.KeepaliveInterval, theirs.KeepaliveInterval)
	differs(theirs.SessionTimeout != section.SessionTimeout, "sessionTimeout is %d here and %d there", section.SessionTimeout, theirs.SessionTimeout)
	if len(diffs) > 0 {
		return no("it does not match the SwitchMLAG %s of the peer Switch %s: %s", remote.Name, name, strings.Join(diffs, "; "))
	}
	ours := section.DeepCopy()
	ours.PeerSwitch, theirs.PeerSwitch = name, sw.Name
	ours.CheckID = mlagCheckID(sw.Name, ours, name, theirs)
	peerConfig := &api.SwitchConfig{}
	if err := r.reader().Get(ctx, client.ObjectKey{Namespace: r.namespace(), Name: name}, peerConfig); client.IgnoreNotFound(err) != nil {
		return nil, "", fmt.Errorf("get SwitchConfig of the MLAG peer %s: %w", name, err)
	}
	return &mlagPairing{own: ours, peer: mlagSide{sw: peerSwitch, sc: peerConfig}}, "", nil
}

// releaseMLAG decides the MLAG section of a switchlet switch and puts it into
// result, whose spec is otherwise complete. result holds the section of the
// switch's SwitchMLAG as push delivery gets it; for a switch delivered by
// push nothing is changed.
func (r *SwitchConfigReconciler) releaseMLAG(ctx context.Context, sw *api.Switch, sources []compileSource, current *api.SwitchConfig, result *compileResult) (mlagRelease, error) {
	if !switchutil.DeliveredBySwitchlet(sw) {
		return mlagRelease{}, nil
	}
	section := result.Spec.MLAG
	result.Spec.MLAG = nil
	own := managedMLAGs(mlagSources(sources), sw.Name)
	if len(own) == 0 {
		// Without a SwitchMLAG the section goes. The switch never deletes
		// MLAG configuration and reports what it kept.
		return mlagRelease{}, nil
	}
	record, held := heldMLAG(sw, current, own)
	keep := func(reason, message string) (mlagRelease, error) {
		result.Spec.MLAG = held
		for _, m := range own {
			id := sourceID("MLAG", m.Name)
			o, kept := result.Outcomes[id], held != nil && held.DomainID == m.Spec.DomainID
			if o.Compiled {
				o = compileOutcome{Reason: reason, Message: message, Kept: kept && section != nil && mlagSameContent(held, section)}
			}
			if kept {
				o.Message += fmt.Sprintf(". The switch keeps MLAG domain %d as it was released before", held.DomainID)
			}
			result.Outcomes[id] = o
		}
		return mlagRelease{annotation: record.encode()}, nil
	}
	if section == nil {
		return keep("", "")
	}
	if len(own) > 1 {
		return keep(compiledReasonMLAGMismatch, fmt.Sprintf("the Switch has %d SwitchMLAGs with managementPolicy Manage; a switch can have one", len(own)))
	}
	id := sourceID("MLAG", own[0].Name)
	pair, problem, err := r.mlagPair(ctx, sw, own[0], section)
	if err != nil {
		return mlagRelease{}, err
	}
	if problem != "" {
		return keep(compiledReasonMLAGMismatch, "MLAG is not released to the switch: "+problem)
	}
	if held != nil && mlagReleased(current) && held.CheckID == pair.own.CheckID {
		// Released stays released: neither an old report nor a disconnected
		// switchlet takes it back.
		result.Spec.MLAG = pair.own
		pair.own.Mode = api.SwitchConfigMLAGApply
		return mlagRelease{annotation: record.encode()}, nil
	}
	if record.FailedCheckID != "" && record.FailedCheckID != pair.own.CheckID {
		record.FailedCheckID, record.Failure = "", ""
	}
	step := decideMLAG(mlagSide{sw, current}, pair, &result.Spec, time.Now())
	if step.write && record.FailedCheckID != "" {
		step.reason = compiledReasonMLAGRolledBack
		step.message = "The switch rolled the MLAG back when it was released, so it is only checked now and does not hold up other configuration. " +
			"After fixing the cause, delete this SwitchMLAG and create it again. The switch reported: " + record.Failure
	}
	if !step.write {
		return keep(step.reason, step.message)
	}
	result.Spec.MLAG = pair.own
	if step.reason == "" {
		pair.own.Mode = api.SwitchConfigMLAGApply
		return mlagRelease{annotation: record.encode()}, nil
	}
	pair.own.Mode = api.SwitchConfigMLAGCheckOnly
	if record.Applied != nil {
		step.message += fmt.Sprintf(". The switch keeps MLAG domain %d as it was applied before the change", record.Applied.DomainID)
	}
	result.Outcomes[id] = compileOutcome{Reason: step.reason, Message: step.message}
	return mlagRelease{annotation: record.encode(), waiting: true}, nil
}

// heldMLAG returns the record to keep on the SwitchConfig, and the section
// that stays while the pair does not match: the released one, or while a
// changed pair is checked the one applied before. Neither outlives its
// SwitchMLAG: own must have one for the same domain and peer.
func heldMLAG(sw *api.Switch, current *api.SwitchConfig, own []*api.SwitchMLAG) (mlagRecord, *api.SwitchConfigMLAG) {
	record, reset := mlagRecordOf(sw, current)
	if reset {
		record.CheckedAfter = ptrTo(metav1.Now())
		return record, nil
	}
	wanted := func(m *api.SwitchConfigMLAG) bool {
		return m != nil && slices.ContainsFunc(own, func(o *api.SwitchMLAG) bool {
			return o.Spec.DomainID == m.DomainID && o.Spec.PeerSwitchRef.Name == m.PeerSwitch
		})
	}
	if !wanted(record.Applied) {
		record.Applied = nil
	}
	if mlagReleaseFailed(current, record) {
		record.FailedCheckID, record.Failure = current.Spec.MLAG.CheckID, "no reason"
		if c := meta.FindStatusCondition(current.Status.Conditions, api.SwitchConfigConditionConfigured); c != nil {
			record.Failure = truncateMessage(c.Message)
		}
	} else if mlagReleased(current) && wanted(current.Spec.MLAG) {
		held := current.Spec.MLAG.DeepCopy()
		if currentGenerationApplied(current) {
			record.Applied = held.DeepCopy()
		}
		return record, held
	}
	if !slices.Contains(mlagCapabilities(current), api.SwitchConfigCapabilityMLAG) {
		// A switchlet that does not know the section refuses the generation.
		return record, nil
	}
	return record, record.Applied.DeepCopy()
}

func (m mlagRecord) encode() string {
	data, err := json.Marshal(m)
	if err != nil {
		// Only strings, numbers and a time: cannot fail.
		panic(err)
	}
	return string(data)
}

func mlagSameContent(a, b *api.SwitchConfigMLAG) bool {
	x, y := *a, *b
	x.PeerSwitch, x.Mode, x.CheckID, y.PeerSwitch, y.Mode, y.CheckID = "", "", "", "", "", ""
	return reflect.DeepEqual(x, y)
}

// mlagStep is the next step of a matching pair that is not released on this
// switch. write is false when the section cannot be sent at all. An empty
// reason releases it.
type mlagStep struct {
	write           bool
	reason, message string
}

// decideMLAG decides that step for own. spec is the compiled spec without
// MLAG. The release is a generation of its own: a failure is then the
// section's and not that of another change.
func decideMLAG(own mlagSide, pair *mlagPairing, spec *api.SwitchConfigSpec, now time.Time) mlagStep {
	checkID, peer := pair.own.CheckID, pair.peer
	for _, s := range []mlagSide{own, peer} {
		if !slices.Contains(mlagCapabilities(s.sc), api.SwitchConfigCapabilityMLAG) {
			problems, _ := s.problems(checkID, now)
			return mlagStep{reason: compiledReasonMLAGPending, message: "MLAG is not sent to the switch: " + strings.Join(problems, "; ")}
		}
	}
	wait := func(reason, format string, args ...any) mlagStep {
		return mlagStep{write: true, reason: reason, message: fmt.Sprintf(format, args...)}
	}
	if record, reset := mlagRecordOf(peer.sw, peer.sc); !reset && (record.FailedCheckID == checkID ||
		(mlagReleaseFailed(peer.sc, record) && peer.sc.Spec.MLAG.CheckID == checkID)) && peer.sw.Name < own.sw.Name {
		return wait(compiledReasonMLAGWaiting, "Switch %s got the MLAG first and rolled it back, so it is not released here; see its SwitchMLAG", peer.sw.Name)
	}
	problems, notEligible := own.problems(checkID, now)
	peerApplied := mlagConfirmed(peer.sw, peer.sc, checkID)
	peerReleased := mlagReleased(peer.sc) && peer.sc.Spec.MLAG.CheckID == checkID
	if peerReleased {
		// Its report ended with its release; what counts now is that it
		// applied the section and is still there.
		if c := meta.FindStatusCondition(peer.sw.Status.Conditions, api.SwitchConditionSwitchletConnected); c == nil || c.Status != metav1.ConditionTrue {
			problems = append(problems, fmt.Sprintf("Switch %s has no connected switchlet (condition %s)", peer.sw.Name, api.SwitchConditionSwitchletConnected))
		}
	} else {
		theirs, no := peer.problems(checkID, now)
		problems, notEligible = append(problems, theirs...), notEligible || no
	}
	if len(problems) > 0 {
		reason := compiledReasonMLAGPending
		if notEligible {
			reason = compiledReasonMLAGNotEligible
		}
		return wait(reason, "The pair matches and is checked on both switches; nothing is written yet: %s", strings.Join(problems, "; "))
	}
	switch {
	case peerReleased && !peerApplied:
		return wait(compiledReasonMLAGWaiting, "Both switches are eligible. Switch %s goes first and has not applied and confirmed the MLAG yet", peer.sw.Name)
	case !peerReleased && peer.sw.Name < own.sw.Name:
		return wait(compiledReasonMLAGWaiting, "Both switches are eligible. Switch %s goes first", peer.sw.Name)
	}
	before, after := withoutMLAG(own.sc.Spec), withoutMLAG(*spec)
	if !specEqual(&before, &after) || !currentGenerationApplied(own.sc) {
		return wait(compiledReasonMLAGPending, "Both switches are eligible. The MLAG follows once the switch applied the rest of its configuration (generation %d, applied %d)", own.sc.Generation, own.sc.Status.AppliedGeneration)
	}
	return mlagStep{write: true}
}

// withoutMLAG returns spec without its MLAG section.
func withoutMLAG(spec api.SwitchConfigSpec) api.SwitchConfigSpec {
	spec.MLAG = nil
	return spec
}

// watchMLAGPeers compiles both switches of a pair again when something
// changed on one that the other side's decision reads. The compiler writes
// none of it unless its decision changed, so the two do not wake each other
// in turns.
func (r *SwitchConfigReconciler) watchMLAGPeers(b *builder.Builder) *builder.Builder {
	return b.
		Watches(&api.Switch{}, handler.EnqueueRequestsFromMapFunc(r.mlagPairSwitches), builder.WithPredicates(mlagSwitchChanged)).
		Watches(&api.SwitchConfig{}, handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []reconcile.Request {
			if obj.GetNamespace() != r.namespace() {
				return nil
			}
			return r.mlagPairSwitches(ctx, obj)
		}), builder.WithPredicates(mlagConfigChanged))
}

// mlagPairSwitches maps a Switch or its SwitchConfig to the switches of every
// SwitchMLAG that names it.
func (r *SwitchConfigReconciler) mlagPairSwitches(ctx context.Context, obj client.Object) []reconcile.Request {
	list := &api.SwitchMLAGList{}
	if err := r.List(ctx, list); err != nil {
		return nil
	}
	seen := map[string]bool{"": true}
	var out []reconcile.Request
	for i := range list.Items {
		m := &list.Items[i].Spec
		if m.SwitchRef.Name != obj.GetName() && m.PeerSwitchRef.Name != obj.GetName() {
			continue
		}
		for _, name := range []string{m.SwitchRef.Name, m.PeerSwitchRef.Name} {
			if !seen[name] {
				seen[name] = true
				out = append(out, reconcile.Request{NamespacedName: client.ObjectKey{Name: name}})
			}
		}
	}
	return out
}

// mlagSwitchChanged passes what a peer's decision reads of a Switch.
var mlagSwitchChanged = predicate.Funcs{
	UpdateFunc: func(e event.UpdateEvent) bool {
		before, ok1 := e.ObjectOld.(*api.Switch)
		after, ok2 := e.ObjectNew.(*api.Switch)
		if !ok1 || !ok2 {
			return true
		}
		connected := func(sw *api.Switch) bool {
			return meta.IsStatusConditionTrue(sw.Status.Conditions, api.SwitchConditionSwitchletConnected)
		}
		return before.UID != after.UID || before.Generation != after.Generation || !before.DeletionTimestamp.Equal(after.DeletionTimestamp) || connected(before) != connected(after)
	},
}

// mlagConfigChanged passes what a peer's decision reads of a SwitchConfig.
var mlagConfigChanged = predicate.Funcs{
	UpdateFunc: func(e event.UpdateEvent) bool {
		before, ok1 := e.ObjectOld.(*api.SwitchConfig)
		after, ok2 := e.ObjectNew.(*api.SwitchConfig)
		if !ok1 || !ok2 {
			return true
		}
		if before.Spec.MLAG == nil && after.Spec.MLAG == nil {
			return slices.Contains(mlagCapabilities(before), api.SwitchConfigCapabilityMLAG) != slices.Contains(mlagCapabilities(after), api.SwitchConfigCapabilityMLAG)
		}
		return before.UID != after.UID || !reflect.DeepEqual(before.Spec.MLAG, after.Spec.MLAG) || !reflect.DeepEqual(before.Status.MLAG, after.Status.MLAG) ||
			before.Generation != after.Generation || before.Status.AppliedGeneration != after.Status.AppliedGeneration || before.Status.FailedGeneration != after.Status.FailedGeneration ||
			!slices.Equal(mlagCapabilities(before), mlagCapabilities(after)) || before.Annotations[switchConfigMLAGAnnotation] != after.Annotations[switchConfigMLAGAnnotation]
	},
}
