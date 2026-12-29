// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	swerrors "github.com/kubermatic-labs/sonic-operator/internal/switchlet/errors"
	switchbackend "github.com/kubermatic-labs/sonic-operator/internal/switchlet/interface"
	pb "github.com/kubermatic-labs/sonic-operator/internal/switchlet/switchletpb"
	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
)

// callErrorCode returns the code of a CallError, or 0.
func callErrorCode(err error) CallCode {
	var call *CallError
	if errors.As(err, &call) {
		return call.Code
	}
	return 0
}

// switchConfigBackend records Ensure calls and fails the configured owner.
type switchConfigBackend struct {
	switchbackend.SwitchBackend
	ensured []string
	failOwn string
}

func (b *switchConfigBackend) GetNetworkResource(context.Context, *swtypes.NetworkRequest) (*swtypes.NetworkResult, *swtypes.Status) {
	return &swtypes.NetworkResult{}, nil
}

func (b *switchConfigBackend) EnsureNetworkResource(_ context.Context, r *swtypes.NetworkRequest) (*swtypes.NetworkResult, *swtypes.Status) {
	b.ensured = append(b.ensured, r.OwnerID)
	if r.OwnerID == b.failOwn {
		return &swtypes.NetworkResult{Message: "conflict"}, swerrors.NewErrorStatus(swerrors.ALREADY_EXISTS, "network identity owned by a different UID or kind")
	}
	return &swtypes.NetworkResult{Exists: true, ConfigurationVerified: true, PersistenceVerified: true, Observed: json.RawMessage(`{}`)}, nil
}

func switchConfigRequest(entries ...[2]string) *pb.ApplySwitchConfigRequest {
	r := &pb.ApplySwitchConfigRequest{SwitchConfigUid: "sc-uid", Generation: 3}
	for _, e := range entries {
		r.Entries = append(r.Entries, &pb.SwitchConfigEntry{Source: e[0] + "/" + e[1], Network: &pb.NetworkRequest{Kind: e[0], OwnerId: e[1], SpecJson: []byte(`{"name":"Vrf` + e[1] + `"}`)}})
	}
	return r
}

// A failing entry does not hold back the entries after it: each is applied
// independently, as on the per-kind write path.
func TestApplySwitchConfigDispatchesInOrderAndIsolatesFailures(t *testing.T) {
	t.Parallel()
	b := &switchConfigBackend{failOwn: "b"}
	s := NewProxyServer(b)
	out, err := s.ApplySwitchConfig(t.Context(), switchConfigRequest([2]string{"VRF", "a"}, [2]string{"VRF", "b"}, [2]string{"VRF", "c"}))
	if err != nil {
		t.Fatal(err)
	}
	if len(b.ensured) != 3 || b.ensured[0] != "a" || b.ensured[1] != "b" || b.ensured[2] != "c" {
		t.Fatalf("dispatch order: %v", b.ensured)
	}
	if out.GetGeneration() != 3 || out.GetStatus().GetCode() != swerrors.ALREADY_EXISTS || len(out.GetResults()) != 3 {
		t.Fatalf("response: %+v", out)
	}
	if r := out.GetResults()[0]; !r.GetAttempted() || r.GetStatus().GetCode() != 0 || !r.GetNetwork().GetConfigurationVerified() {
		t.Fatalf("first entry: %+v", r)
	}
	if r := out.GetResults()[1]; !r.GetAttempted() || r.GetStatus().GetCode() != swerrors.ALREADY_EXISTS || r.GetNetwork() == nil {
		t.Fatalf("failed entry must keep its evidence: %+v", r)
	}
	if r := out.GetResults()[2]; !r.GetAttempted() || r.GetStatus().GetCode() != 0 || !r.GetNetwork().GetConfigurationVerified() {
		t.Fatalf("entry after a failure must still be applied: %+v", r)
	}
}

// A cancelled request dispatches nothing more and reports the rest as not
// attempted.
func TestApplySwitchConfigStopsWhenCancelled(t *testing.T) {
	t.Parallel()
	b := &switchConfigBackend{}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	out, err := NewProxyServer(b).ApplySwitchConfig(ctx, switchConfigRequest([2]string{"VRF", "a"}, [2]string{"VRF", "b"}))
	if err != nil {
		t.Fatal(err)
	}
	if len(b.ensured) != 0 || out.GetStatus().GetCode() == 0 {
		t.Fatalf("cancelled request dispatched %v, status %+v", b.ensured, out.GetStatus())
	}
	for _, r := range out.GetResults() {
		if r.GetAttempted() || r.GetStatus().GetCode() == 0 {
			t.Fatalf("entry of a cancelled request: %+v", r)
		}
	}
}

func TestApplySwitchConfigRejectsInvalidGenerationsBeforeAnyWrite(t *testing.T) {
	t.Parallel()
	for name, request := range map[string]*pb.ApplySwitchConfigRequest{
		"no generation":    {SwitchConfigUid: "sc", Entries: switchConfigRequest([2]string{"VRF", "a"}).Entries},
		"no uid":           {Generation: 1, Entries: switchConfigRequest([2]string{"VRF", "a"}).Entries},
		"duplicate source": switchConfigRequest([2]string{"VRF", "a"}, [2]string{"VRF", "a"}),
		"unknown kind":     switchConfigRequest([2]string{"VRF", "a"}, [2]string{"Unknown", "b"}),
		"missing owner":    switchConfigRequest([2]string{"VRF", "a"}, [2]string{"VRF", ""}),
		"missing request":  {SwitchConfigUid: "sc", Generation: 1, Entries: []*pb.SwitchConfigEntry{{Source: "VRF/a"}}},
	} {
		t.Run(name, func(t *testing.T) {
			b := &switchConfigBackend{}
			_, err := NewProxyServer(b).ApplySwitchConfig(t.Context(), request)
			if callErrorCode(err) != CodeInvalidArgument {
				t.Fatalf("want InvalidArgument, got %v", err)
			}
			if len(b.ensured) != 0 {
				t.Fatalf("invalid generation dispatched %v", b.ensured)
			}
		})
	}
}

// NewProxyServer returns a server backed by the given SwitchBackend, without a
// transaction engine.
func NewProxyServer(switchSwitchletImpl switchbackend.SwitchBackend) *proxyServer {
	return &proxyServer{SwitchBackend: switchSwitchletImpl}
}
