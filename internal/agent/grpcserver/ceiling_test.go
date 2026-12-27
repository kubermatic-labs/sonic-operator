// SPDX-License-Identifier: Apache-2.0

package grpcserver

import (
	"context"
	"testing"

	"github.com/kubermatic-labs/sonic-operator/internal/agent/ceiling"
	pb "github.com/kubermatic-labs/sonic-operator/pkg/agent/proto"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func gate(t *testing.T, c ceiling.Ceiling, method string, req any) error {
	t.Helper()
	handler := func(context.Context, any) (any, error) { return nil, nil }
	info := &grpc.UnaryServerInfo{FullMethod: method}
	if c.ObserveOnly() {
		if _, err := readOnlyInterceptor(context.Background(), req, info, handler); err != nil {
			return err
		}
	}
	_, err := ceilingWriteGate(c)(context.Background(), req, info, handler)
	return err
}

func TestWriteCeilingGates(t *testing.T) {
	vrf := &pb.ApplySwitchConfigRequest{SwitchConfigUid: "uid", Generation: 1, Entries: []*pb.SwitchConfigEntry{{Source: "VRF/a", Network: &pb.NetworkRequest{Kind: "VRF", OwnerId: "o", SpecJson: []byte(`{}`)}}}}
	acl := &pb.ApplySwitchConfigRequest{SwitchConfigUid: "uid", Generation: 1, Entries: []*pb.SwitchConfigEntry{{Source: "ACLPolicy/a", Network: &pb.NetworkRequest{Kind: "ACLPolicy", OwnerId: "o", SpecJson: []byte(`{}`)}}}}
	vlan := &pb.ApplySwitchConfigRequest{SwitchConfigUid: "uid", Generation: 1, Entries: append(vrf.Entries[:1:1], &pb.SwitchConfigEntry{Source: "VLAN/a", Network: &pb.NetworkRequest{Kind: "VLAN", OwnerId: "o", SpecJson: []byte(`{}`)}})}
	system := &pb.ApplySwitchConfigRequest{SwitchConfigUid: "uid", Generation: 1, Entries: append(vrf.Entries[:1:1], &pb.SwitchConfigEntry{Source: "System/a", Network: &pb.NetworkRequest{Kind: "System", OwnerId: "o", SpecJson: []byte(`{}`)}})}
	parse := func(s string) ceiling.Ceiling {
		c, err := ceiling.Parse(s)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	for _, tt := range []struct {
		name    string
		ceiling string
		method  string
		req     any
		allowed bool
	}{
		{"observe-only refuses a SwitchConfig", "observe-only", pb.SwitchAgentService_ApplySwitchConfig_FullMethodName, vrf, false},
		{"observe-only refuses base writes", "observe-only", pb.SwitchAgentService_SetInterfaceAdminStatus_FullMethodName, &pb.SetInterfaceAdminStatusRequest{}, false},
		{"observe-only serves reads", "observe-only", pb.SwitchAgentService_GetNetworkResource_FullMethodName, &pb.NetworkRequest{}, true},
		{"network admits a SwitchConfig", "network", pb.SwitchAgentService_ApplySwitchConfig_FullMethodName, vrf, true},
		{"network refuses traffic policy entries", "network", pb.SwitchAgentService_ApplySwitchConfig_FullMethodName, acl, false},
		{"traffic policy admits them", "network,traffic-policy", pb.SwitchAgentService_ApplySwitchConfig_FullMethodName, acl, true},
		{"network alone refuses VLAN entries", "network", pb.SwitchAgentService_ApplySwitchConfig_FullMethodName, vlan, false},
		{"base alone refuses VLAN entries", "base", pb.SwitchAgentService_ApplySwitchConfig_FullMethodName, vlan, false},
		{"base and network admit them", "base,network", pb.SwitchAgentService_ApplySwitchConfig_FullMethodName, vlan, true},
		{"network refuses host entries", "base,network", pb.SwitchAgentService_ApplySwitchConfig_FullMethodName, system, false},
		{"host admits them", "base,network,host", pb.SwitchAgentService_ApplySwitchConfig_FullMethodName, system, true},
		{"network refuses base writes", "network", pb.SwitchAgentService_SaveConfig_FullMethodName, &pb.SaveConfigRequest{}, false},
		{"network refuses breakout", "network", pb.SwitchAgentService_ReconcilePortBreakout_FullMethodName, &pb.PortBreakoutRequest{}, false},
		{"base admits base writes", "base", pb.SwitchAgentService_EnsureVLAN_FullMethodName, &pb.EnsureVLANRequest{}, true},
		{"base refuses network writes", "base", pb.SwitchAgentService_EnsureNetworkResource_FullMethodName, &pb.NetworkRequest{Kind: "VRF"}, false},
		{"breakout admits breakout", "breakout", pb.SwitchAgentService_ReconcilePortBreakout_FullMethodName, &pb.PortBreakoutRequest{}, true},
		{"authoritative VLANs", "authoritative-vlans", pb.SwitchAgentService_ReconcileVLANAuthority_FullMethodName, &pb.VLANAuthorityRequest{}, true},
		{"authoritative VLANs refused", "network", pb.SwitchAgentService_ReleaseVLANAuthority_FullMethodName, &pb.ReleaseVLANAuthorityRequest{}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := gate(t, parse(tt.ceiling), tt.method, tt.req)
			if tt.allowed && err != nil {
				t.Fatalf("refused: %v", err)
			}
			if !tt.allowed && status.Code(err) != codes.PermissionDenied {
				t.Fatalf("not refused: %v", err)
			}
		})
	}
}
