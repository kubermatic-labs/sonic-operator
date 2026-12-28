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

func switchConfigRequest(entries ...[2]string) *pb.ApplySwitchConfigRequest {
	r := &pb.ApplySwitchConfigRequest{SwitchConfigUid: "sc-uid", Generation: 3}
	for _, e := range entries {
		r.Entries = append(r.Entries, &pb.SwitchConfigEntry{Source: e[0] + "/" + e[1], Network: &pb.NetworkRequest{Kind: e[0], OwnerId: e[1], SpecJson: []byte(`{"name":"Vrf` + e[1] + `"}`)}})
	}
	return r
}

func TestWriteGateAppliesPerKindGatesToEverySwitchConfigEntry(t *testing.T) {
	t.Parallel()
	type gates struct{ readOnly, network, migration, traffic, redundancy bool }
	all := gates{network: true, migration: true, traffic: true, redundancy: true}
	for _, tc := range []struct {
		name    string
		gates   gates
		kinds   []string
		allowed bool
	}{
		{"all allowed", all, []string{"VRF", "ACLPolicy", "VLANVNI"}, true},
		{"read-only", gates{readOnly: true, network: true, migration: true, traffic: true, redundancy: true}, []string{"VRF"}, false},
		{"network disabled", gates{traffic: true, redundancy: true}, []string{"VRF"}, false},
		{"traffic entry without traffic gate", gates{network: true, redundancy: true}, []string{"VRF", "ACLPolicy"}, false},
		{"redundancy entry without redundancy gate", gates{network: true, traffic: true}, []string{"VRF", "VLANVNI"}, false},
		{"migration entry without migration gate", gates{network: true, traffic: true, redundancy: true}, []string{"FRRMigration"}, false},
		{"plain network kinds", gates{network: true}, []string{"VRF", "BGPPeer"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := &pb.ApplySwitchConfigRequest{SwitchConfigUid: "sc", Generation: 1}
			for i, k := range tc.kinds {
				request.Entries = append(request.Entries, &pb.SwitchConfigEntry{Source: k + "/x", Network: &pb.NetworkRequest{Kind: k, OwnerId: string(rune('a' + i))}})
			}
			called := false
			gate := ceilingWriteGate(ceiling.FromLegacy(ceiling.Legacy{ReadOnly: tc.gates.readOnly, Network: tc.gates.network, FRRMigration: tc.gates.migration, TrafficPolicy: tc.gates.traffic, Redundancy: tc.gates.redundancy}))
			_, err := gate(t.Context(), request, &grpc.UnaryServerInfo{FullMethod: pb.SwitchAgentService_ApplySwitchConfig_FullMethodName}, func(context.Context, any) (any, error) {
				called = true
				return nil, nil
			})
			if tc.allowed != (err == nil) || called != tc.allowed {
				t.Fatalf("allowed=%v err=%v called=%v", tc.allowed, err, called)
			}
			if !tc.allowed && status.Code(err) != codes.PermissionDenied {
				t.Fatalf("want PermissionDenied, got %v", err)
			}
		})
	}
}

func TestWriteGateKeepsSingleNetworkGates(t *testing.T) {
	t.Parallel()
	gate := ceilingWriteGate(ceiling.FromLegacy(ceiling.Legacy{Network: true}))
	for kind, allowed := range map[string]bool{"VRF": true, "ACLPolicy": false, "MLAG": false, "FRRMigration": false} {
		for _, method := range []string{pb.SwitchAgentService_EnsureNetworkResource_FullMethodName, pb.SwitchAgentService_RecoverNetworkResource_FullMethodName} {
			_, err := gate(t.Context(), &pb.NetworkRequest{Kind: kind}, &grpc.UnaryServerInfo{FullMethod: method}, func(context.Context, any) (any, error) { return nil, nil })
			if allowed != (err == nil) {
				t.Fatalf("%s %s: allowed=%v err=%v", method, kind, allowed, err)
			}
		}
	}
}

func TestReadOnlyRejectsSwitchConfigDelivery(t *testing.T) {
	t.Parallel()
	_, err := readOnlyInterceptor(t.Context(), switchConfigRequest([2]string{"VRF", "a"}), &grpc.UnaryServerInfo{FullMethod: pb.SwitchAgentService_ApplySwitchConfig_FullMethodName}, func(context.Context, any) (any, error) {
		t.Fatal("handler called in read-only mode")
		return nil, nil
	})
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("want PermissionDenied, got %v", err)
	}
}
