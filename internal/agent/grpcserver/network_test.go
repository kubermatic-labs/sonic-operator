// SPDX-License-Identifier: Apache-2.0

package grpcserver

import (
	"context"
	"encoding/json"
	"testing"

	switchAgent "github.com/kubermatic-labs/sonic-operator/internal/agent/interface"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
	pb "github.com/kubermatic-labs/sonic-operator/pkg/agent/proto"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type networkBackend struct {
	switchAgent.SwitchAgent
	result *agent.NetworkResult
	status *agent.Status
}

func (b networkBackend) GetNetworkResource(context.Context, *agent.NetworkRequest) (*agent.NetworkResult, *agent.Status) {
	return b.result, b.status
}
func (b networkBackend) EnsureNetworkResource(context.Context, *agent.NetworkRequest) (*agent.NetworkResult, *agent.Status) {
	return b.result, b.status
}

func TestNetworkServerValidation(t *testing.T) {
	t.Parallel()
	s := NewProxyServer(networkBackend{result: &agent.NetworkResult{ConfigurationVerified: true, Observed: json.RawMessage(`{}`)}, status: &agent.Status{Code: 500, Message: "save pending"}})
	for _, tc := range []struct {
		name    string
		request *pb.NetworkRequest
	}{
		{"nil", nil}, {"unknown kind", &pb.NetworkRequest{Kind: "CONFIG_DB", OwnerId: "uid", SpecJson: []byte(`{}`)}},
		{"missing owner", &pb.NetworkRequest{Kind: "VRF", SpecJson: []byte(`{}`)}},
		{"not object", &pb.NetworkRequest{Kind: "VRF", OwnerId: "uid", SpecJson: []byte(`[]`)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := s.EnsureNetworkResource(t.Context(), tc.request); status.Code(err) != codes.InvalidArgument {
				t.Fatalf("err=%v", err)
			}
		})
	}
	r := &pb.NetworkRequest{Kind: "VRF", OwnerId: "uid", SpecJson: []byte(`{"name":"VrfTest"}`)}
	out, err := s.EnsureNetworkResource(t.Context(), r)
	if err != nil || out.GetStatus().GetCode() != 500 || !out.GetResult().GetConfigurationVerified() {
		t.Fatalf("lost error evidence: %+v %v", out, err)
	}
	if _, err := NewProxyServer(nilReadBackend{}).GetNetworkResource(t.Context(), r); status.Code(err) != codes.Unimplemented {
		t.Fatal(err)
	}
	if _, err := NewProxyServer(networkBackend{}).GetNetworkResource(t.Context(), r); status.Code(err) != codes.Internal {
		t.Fatal(err)
	}
}

func TestNetworkServerBufferRepairEligibility(t *testing.T) {
	s := NewProxyServer(networkBackend{result: &agent.NetworkResult{Exists: true, ConfigurationVerified: true, PersistenceVerified: true, BufferRepairEligible: true}})
	out, err := s.GetNetworkResource(t.Context(), &pb.NetworkRequest{Kind: "BufferProfile", OwnerId: "owner", SpecJson: []byte(`{"name":"A"}`)})
	if err != nil || !out.GetResult().GetBufferRepairEligible() || out.GetResult().GetRuntimeVerified() || !out.GetResult().GetPersistenceVerified() {
		t.Fatalf("lost repair/persistence contract: %+v %v", out, err)
	}
}
