// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	swerrors "github.com/kubermatic-labs/sonic-operator/internal/switchlet/errors"
	pb "github.com/kubermatic-labs/sonic-operator/internal/switchlet/switchletpb"
	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
)

// peerBackend records the writes and reads of a generation with BGP peers.
type peerBackend struct {
	*txBackend
	state *swtypes.BGPState
	log   []string
	// notInEffect is the kind that never takes effect, unreadable the kind
	// whose runtime cannot be observed, and failWrite the write that fails.
	notInEffect, unreadable, failWrite string
}

func (b *peerBackend) BGPState(context.Context) (*swtypes.BGPState, error) { return b.state, nil }

func (b *peerBackend) note(op string, r *swtypes.NetworkRequest) string {
	var s struct {
		AdminState string `json:"adminState"`
	}
	_ = json.Unmarshal(r.Spec, &s)
	entry := strings.TrimSuffix(op+" "+r.Kind+" "+s.AdminState, " ")
	b.log = append(b.log, entry)
	return entry
}

func (b *peerBackend) GetNetworkResource(ctx context.Context, r *swtypes.NetworkRequest) (*swtypes.NetworkResult, *swtypes.Status) {
	b.note("get", r)
	out, st := b.txBackend.GetNetworkResource(ctx, r)
	if r.Kind == b.notInEffect {
		out.RuntimeVerified, out.Observed = false, json.RawMessage(`{"reason":"no hardware map"}`)
	}
	if r.Kind == b.unreadable {
		out.RuntimeVerified = false
		return out, swerrors.NewErrorStatus(swerrors.SERVER_ERROR, "runtime observation failed: test")
	}
	return out, st
}

func (b *peerBackend) EnsureNetworkResource(ctx context.Context, r *swtypes.NetworkRequest) (*swtypes.NetworkResult, *swtypes.Status) {
	if b.note("write", r) == b.failWrite {
		return nil, swerrors.NewErrorStatus(swerrors.BAD_REQUEST, "refused by the test")
	}
	return b.txBackend.EnsureNetworkResource(ctx, r)
}

func peerServer(t *testing.T, state *swtypes.BGPState) (*proxyServer, *peerBackend, *pb.ApplySwitchConfigRequest) {
	t.Helper()
	s, tx, _ := txServer(t)
	b := &peerBackend{txBackend: tx, state: state}
	s.SwitchBackend = b
	request := &pb.ApplySwitchConfigRequest{SwitchConfigUid: "sc", Generation: 1}
	for _, e := range [][2]string{
		{"BGP", `{"localASN":65001,"prefixes":["192.0.2.1/32"]}`},
		{"BGPPeer", `{"address":"192.0.2.2","adminState":"Up"}`},
		{"EVPN", `{"tunnel":"vtep1","adminState":"Up"}`},
		{"EVPNPeer", `{"address":"192.0.2.2","adminState":"Up"}`},
		{"ACLPolicy", `{"name":"a"}`},
	} {
		request.Entries = append(request.Entries, &pb.SwitchConfigEntry{Source: e[0] + "/x", Network: &pb.NetworkRequest{Kind: e[0], OwnerId: "uid-" + e[0], SpecJson: []byte(e[1])}})
	}
	return s, b, request
}

func emptyBGPState() *swtypes.BGPState {
	return &swtypes.BGPState{Instances: map[string]bool{}, Peers: map[string]string{}, EVPNPeers: map[string]string{}}
}

func applyLocal(t *testing.T, s *proxyServer, request *pb.ApplySwitchConfigRequest) *pb.ApplySwitchConfigResponse {
	t.Helper()
	out, err := s.ApplySwitchConfig(onConnection(t.Context(), "c1"), request)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func writes(log []string) []string {
	return slices.DeleteFunc(slices.Clone(log), func(s string) bool { return strings.HasPrefix(s, "get") })
}

var stagedWrites = []string{"write BGP", "write BGP", "write BGPPeer Down", "write EVPN Up", "write EVPNPeer Down", "write ACLPolicy", "write EVPNPeer Up", "write BGPPeer Up"}

// A switchlet writes the whole generation with its new peers Down, checks
// it, and then enables the EVPN peers before the BGP peers.
func TestSwitchletEnablesNewPeersLast(t *testing.T) {
	s, b, request := peerServer(t, emptyBGPState())
	out := applyLocal(t, s, request)
	if out.GetStatus().GetCode() != swerrors.CONFIRMATION_REQUIRED || len(out.GetResults()) != len(request.GetEntries()) {
		t.Fatalf("%v", out)
	}
	for i, r := range out.GetResults() {
		if r.GetSource() != request.GetEntries()[i].GetSource() || r.GetStatus().GetCode() != 0 || !r.GetAttempted() {
			t.Fatalf("result %d: %v", i, r)
		}
	}
	if got := writes(b.log); !slices.Equal(got, stagedWrites) {
		t.Fatalf("writes %q", got)
	}
	enable := slices.Index(b.log, "write EVPNPeer Up")
	for _, entry := range []string{"get BGP", "get BGPPeer Down", "get EVPN Up", "get EVPNPeer Down", "get ACLPolicy"} {
		if i := slices.Index(b.log[slices.Index(b.log, "write ACLPolicy"):enable], entry); i < 0 {
			t.Fatalf("%s is not checked before the first peer is enabled: %q", entry, b.log)
		}
	}
	if last := b.log[len(b.log)-5:]; !slices.Contains(last, "get BGPPeer Up") || !slices.Contains(last, "get EVPNPeer Up") {
		t.Fatalf("the enabled peers are not verified: %q", b.log)
	}
}

// No peer is enabled when the rest of the generation is not in effect or an
// earlier write failed, and the generation is rolled back.
func TestSwitchletEnablesNoPeerAfterFailure(t *testing.T) {
	for _, tc := range []struct{ notInEffect, failWrite, message, last string }{
		{notInEffect: "BGPPeer", message: "BGPPeer/x: configured, but not in effect on the switch: no hardware map", last: "write ACLPolicy"},
		{notInEffect: "EVPN", message: "no BGP or EVPN peer was enabled", last: "write ACLPolicy"},
		{failWrite: "write BGPPeer Down", message: "refused by the test", last: "write ACLPolicy"},
		{failWrite: "write EVPNPeer Up", message: "refused by the test", last: "write EVPNPeer Up"},
	} {
		t.Run(tc.notInEffect+tc.failWrite, func(t *testing.T) {
			s, b, request := peerServer(t, emptyBGPState())
			b.notInEffect, b.failWrite = tc.notInEffect, tc.failWrite
			out := applyLocal(t, s, request)
			if out.GetStatus().GetCode() != swerrors.ROLLED_BACK || !strings.Contains(out.GetStatus().GetMessage(), tc.message) {
				t.Fatalf("%v", out.GetStatus())
			}
			if got := writes(b.log); got[len(got)-1] != tc.last || slices.Contains(got, "write BGPPeer Up") {
				t.Fatalf("writes %q", got)
			}
			if len(b.applied) != 0 || len(b.saved) != 0 {
				t.Fatalf("not rolled back: %v, saved %v", b.applied, b.saved)
			}
		})
	}
}

// The refusal names every entry that is not in effect, not only the first.
func TestSwitchletNamesAllEntriesNotInEffect(t *testing.T) {
	s, b, request := peerServer(t, emptyBGPState())
	b.unreadable, b.notInEffect = "BGPPeer", "EVPN"
	out := applyLocal(t, s, request)
	want := "2 entries (BGPPeer/x, EVPN/x): BGPPeer/x: runtime observation failed: test; EVPN/x: configured, but not in effect on the switch: no hardware map"
	if out.GetStatus().GetCode() != swerrors.ROLLED_BACK || !strings.Contains(out.GetStatus().GetMessage(), want) {
		t.Fatalf("%v", out.GetStatus())
	}

	response := &pb.ApplySwitchConfigResponse{}
	var entries []int
	for i := range maxNotInEffect + 2 {
		response.Results = append(response.Results, &pb.SwitchConfigEntryResult{Source: fmt.Sprintf("VLANVNI/%d", i), Status: &pb.Status{Code: 1, Message: strings.Repeat("m", 500)}})
		entries = append(entries, i)
	}
	err := requireInEffect(response, entries)
	// The status of the SwitchConfig keeps the first 2048 characters.
	want = "12 entries (VLANVNI/0, VLANVNI/1, VLANVNI/2, VLANVNI/3, VLANVNI/4, VLANVNI/5, VLANVNI/6, VLANVNI/7, VLANVNI/8, VLANVNI/9, and 2 more): VLANVNI/0: mmm"
	if err == nil || !strings.HasPrefix(err.Error(), want) || strings.Count(err.Error(), ": mmm") != maxNotInEffect {
		t.Fatalf("%v", err)
	}
}

// A running session is not staged. EVPN is not added to one, and nothing is
// written then.
func TestSwitchletKeepsRunningSessions(t *testing.T) {
	state := emptyBGPState()
	state.Instances["default"], state.Peers["default|192.0.2.2"], state.EVPNPeers["default|192.0.2.2"] = true, "up", "up"
	s, b, request := peerServer(t, state)
	if out := applyLocal(t, s, request); out.GetStatus().GetCode() != swerrors.CONFIRMATION_REQUIRED {
		t.Fatalf("%v", out)
	}
	if got, want := writes(b.log), []string{"write BGP", "write BGPPeer Up", "write EVPN Up", "write EVPNPeer Up", "write ACLPolicy"}; !slices.Equal(got, want) {
		t.Fatalf("writes %q", got)
	}

	state = emptyBGPState()
	state.Instances["default"], state.Peers["default|192.0.2.2"] = true, "up"
	s, b, request = peerServer(t, state)
	out := applyLocal(t, s, request)
	if out.GetStatus().GetCode() != swerrors.ROLLED_BACK || !strings.Contains(out.GetStatus().GetMessage(), "EVPNPeer/x refused: the BGP session to 192.0.2.2 is enabled") {
		t.Fatalf("%v", out.GetStatus())
	}
	if got := writes(b.log); len(got) != 0 {
		t.Fatalf("writes %q", got)
	}
}
