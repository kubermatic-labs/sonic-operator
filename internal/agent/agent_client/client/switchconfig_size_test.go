// SPDX-License-Identifier: Apache-2.0

package client

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"

	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
	pb "github.com/kubermatic-labs/sonic-operator/pkg/agent/proto"
)

type evidenceServer struct {
	pb.UnimplementedSwitchAgentServiceServer
	evidence []byte
	batches  bool
}

func (s evidenceServer) ApplySwitchConfig(_ context.Context, r *pb.ApplySwitchConfigRequest) (*pb.ApplySwitchConfigResponse, error) {
	out := &pb.ApplySwitchConfigResponse{Status: &pb.Status{}, Generation: r.GetGeneration(), Transactional: true, VlanvniBatchSupported: s.batches}
	for _, e := range r.GetEntries() {
		out.Results = append(out.Results, &pb.SwitchConfigEntryResult{Source: e.GetSource(), Attempted: true, Status: &pb.Status{}, Network: &pb.NetworkResult{Exists: true, ObservedJson: s.evidence}})
	}
	return out, nil
}

// The largest delivery the manager sends to an agent that handles VLANVNI
// entries together (switchConfigMaxVLANVNIEntries in internal/controller),
// with the most route targets the API allows, passes the agent's 4 MiB limit
// for a request, and its answer with the most evidence per mapping passes the
// client's (#221).
func TestApplySwitchConfigLargestVLANVNIDeliveryFitsTheMessageLimits(t *testing.T) {
	const entries, routeTargets, evidence = 256, 64, 44 << 10
	listener := bufconn.Listen(1 << 20)
	server := grpc.NewServer(grpc.MaxRecvMsgSize(4 << 20)) // as the agent's (Start)
	pb.RegisterSwitchAgentServiceServer(server, evidenceServer{evidence: append(append([]byte(`{"fdb":"`), bytes.Repeat([]byte("a"), evidence)...), `"}`...), batches: true})
	go func() { _ = server.Serve(listener) }()
	defer server.Stop()
	conn, err := grpc.NewClient("passthrough:///agent", grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()

	d := &agent.SwitchConfigDelivery{SwitchConfigUID: "sc-uid", Generation: 1, Ownership: &agent.SwitchConfigOwnership{}}
	for i := range entries {
		var imports, exports []string
		for j := range routeTargets {
			imports = append(imports, fmt.Sprintf("255.255.%d.%d:10000", i, j))
			exports = append(exports, fmt.Sprintf("255.254.%d.%d:10000", i, j))
		}
		spec, err := json.Marshal(map[string]any{"tunnel": "vtep1", "vlanID": i + 1, "vni": 16000000 + i, "routeDistinguisher": fmt.Sprintf("255.255.255.255:%d", i), "importRouteTargets": imports, "exportRouteTargets": exports})
		if err != nil {
			t.Fatal(err)
		}
		owner := fmt.Sprintf("00000000-0000-0000-0000-%012d", i)
		d.Entries = append(d.Entries, agent.SwitchConfigEntry{Source: fmt.Sprintf("VLANVNI/%0253d", i), Network: &agent.NetworkRequest{Kind: "VLANVNI", OwnerID: owner, Spec: spec}})
		d.Ownership.Claims = append(d.Ownership.Claims, agent.ClaimID("VLANVNI", owner))
	}
	c := &defaultSwitchAgentClient{client: pb.NewSwitchAgentServiceClient(conn)}
	results, report, err := c.ApplySwitchConfigReport(t.Context(), d)
	if err != nil || len(results) != entries || !report.VLANVNIBatchSupported {
		t.Fatalf("%d results, report %+v: %v", len(results), report, err)
	}
}

// An older agent's answer does not have the field.
func TestApplySwitchConfigReportOfAnOlderAgent(t *testing.T) {
	d := &agent.SwitchConfigDelivery{SwitchConfigUID: "sc-uid", Generation: 1}
	c := &defaultSwitchAgentClient{client: olderAgentClient{}}
	_, report, err := c.ApplySwitchConfigReport(t.Context(), d)
	if err != nil || !report.Transactional || report.VLANVNIBatchSupported {
		t.Fatalf("report %+v: %v", report, err)
	}
}

type olderAgentClient struct{ pb.SwitchAgentServiceClient }

func (olderAgentClient) ApplySwitchConfig(ctx context.Context, r *pb.ApplySwitchConfigRequest, _ ...grpc.CallOption) (*pb.ApplySwitchConfigResponse, error) {
	return evidenceServer{}.ApplySwitchConfig(ctx, r)
}
