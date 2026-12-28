// SPDX-License-Identifier: Apache-2.0

package agent_server

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	pb "github.com/kubermatic-labs/sonic-operator/internal/agent/agentpb"
	agenterrors "github.com/kubermatic-labs/sonic-operator/internal/agent/errors"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
)

// peerBackend records the writes and reads of a generation with BGP peers.
type peerBackend struct {
	*txBackend
	state *agent.BGPState
	log   []string
	// notInEffect is the kind that never takes effect, and failWrite the
	// write that fails.
	notInEffect, failWrite string
}

func (b *peerBackend) BGPState(context.Context) (*agent.BGPState, error) { return b.state, nil }

func (b *peerBackend) note(op string, r *agent.NetworkRequest) string {
	var s struct {
		AdminState string `json:"adminState"`
	}
	_ = json.Unmarshal(r.Spec, &s)
	entry := strings.TrimSuffix(op+" "+r.Kind+" "+s.AdminState, " ")
	b.log = append(b.log, entry)
	return entry
}

func (b *peerBackend) GetNetworkResource(ctx context.Context, r *agent.NetworkRequest) (*agent.NetworkResult, *agent.Status) {
	b.note("get", r)
	out, st := b.txBackend.GetNetworkResource(ctx, r)
	if r.Kind == b.notInEffect {
		out.RuntimeVerified, out.Observed = false, json.RawMessage(`{"reason":"no hardware map"}`)
	}
	return out, st
}

func (b *peerBackend) EnsureNetworkResource(ctx context.Context, r *agent.NetworkRequest) (*agent.NetworkResult, *agent.Status) {
	if b.note("write", r) == b.failWrite {
		return nil, agenterrors.NewErrorStatus(agenterrors.BAD_REQUEST, "refused by the test")
	}
	return b.txBackend.EnsureNetworkResource(ctx, r)
}

func peerServer(t *testing.T, state *agent.BGPState) (*proxyServer, *peerBackend, *pb.ApplySwitchConfigRequest) {
	t.Helper()
	s, tx, _ := txServer(t)
	b := &peerBackend{txBackend: tx, state: state}
	s.SwitchAgent, s.switchlet = b, true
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

func emptyBGPState() *agent.BGPState {
	return &agent.BGPState{Instances: map[string]bool{}, Peers: map[string]string{}, EVPNPeers: map[string]string{}}
}

func applyLocal(t *testing.T, s *proxyServer, request *pb.ApplySwitchConfigRequest) *pb.ApplySwitchConfigResponse {
	t.Helper()
	out, err := s.ApplySwitchConfig(context.WithValue(onConnection(t.Context(), "c1"), localApply{}, true), request)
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
	if out.GetStatus().GetCode() != agenterrors.CONFIRMATION_REQUIRED || len(out.GetResults()) != len(request.GetEntries()) {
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
			if out.GetStatus().GetCode() != agenterrors.ROLLED_BACK || !strings.Contains(out.GetStatus().GetMessage(), tc.message) {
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

// A running session is not staged. EVPN is not added to one, and nothing is
// written then.
func TestSwitchletKeepsRunningSessions(t *testing.T) {
	state := emptyBGPState()
	state.Instances["default"], state.Peers["default|192.0.2.2"], state.EVPNPeers["default|192.0.2.2"] = true, "up", "up"
	s, b, request := peerServer(t, state)
	if out := applyLocal(t, s, request); out.GetStatus().GetCode() != agenterrors.CONFIRMATION_REQUIRED {
		t.Fatalf("%v", out)
	}
	if got, want := writes(b.log), []string{"write BGP", "write BGPPeer Up", "write EVPN Up", "write EVPNPeer Up", "write ACLPolicy"}; !slices.Equal(got, want) {
		t.Fatalf("writes %q", got)
	}

	state = emptyBGPState()
	state.Instances["default"], state.Peers["default|192.0.2.2"] = true, "up"
	s, b, request = peerServer(t, state)
	out := applyLocal(t, s, request)
	if out.GetStatus().GetCode() != agenterrors.ROLLED_BACK || !strings.Contains(out.GetStatus().GetMessage(), "EVPNPeer/x refused: the BGP session to 192.0.2.2 is enabled") {
		t.Fatalf("%v", out.GetStatus())
	}
	if got := writes(b.log); len(got) != 0 {
		t.Fatalf("writes %q", got)
	}
}

// Push delivery writes the entries as the manager sends them.
func TestPushDeliveryDoesNotStagePeers(t *testing.T) {
	s, b, request := peerServer(t, emptyBGPState())
	s.switchlet = false
	if out := applyLocal(t, s, request); out.GetStatus().GetCode() != agenterrors.CONFIRMATION_REQUIRED {
		t.Fatalf("%v", out)
	}
	want := make([]string, 0, 5)
	for _, e := range []string{"BGP", "BGPPeer Up", "EVPN Up", "EVPNPeer Up", "ACLPolicy"} {
		want = append(want, fmt.Sprintf("write %s", e))
	}
	if got := writes(b.log); !slices.Equal(got, want) {
		t.Fatalf("writes %q", got)
	}
}
