// SPDX-License-Identifier: Apache-2.0
package grpcserver

import (
	"context"
	"testing"

	agentserver "github.com/kubermatic-labs/sonic-operator/internal/agent/agent_server"

	hp "github.com/kubermatic-labs/sonic-operator/internal/agent/hostproto"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/stats"
	"google.golang.org/grpc/status"
)

func TestHostWriteGateBeforeDecode(t *testing.T) {
	s := &hostServer{writes: false}
	if _, e := s.Ensure(context.Background(), &hp.HostRequest{ConfigurationJson: []byte("secret malformed")}); status.Code(e) != codes.PermissionDenied {
		t.Fatalf("gate: %v", e)
	}
	if _, e := s.Confirm(context.Background(), &hp.HostConfirmation{}); status.Code(e) != codes.PermissionDenied {
		t.Fatalf("confirm gate: %v", e)
	}
}
func TestHostConnectionIdentityIsTransportScoped(t *testing.T) {
	h := hostConnectionStats{}
	a := h.TagConn(context.Background(), &stats.ConnTagInfo{})
	b := h.TagConn(context.Background(), &stats.ConnTagInfo{})
	if agentserver.Connection(a) == "" || agentserver.Connection(a) == agentserver.Connection(b) {
		t.Fatal("connection identities not unique")
	}
	if agentserver.Connection(h.TagRPC(a, &stats.RPCTagInfo{})) != agentserver.Connection(a) {
		t.Fatal("RPC lost transport binding")
	}
	if agentserver.Connection(context.Background()) != "" {
		t.Fatal("absent transport proof accepted")
	}
}
