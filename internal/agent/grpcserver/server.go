// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

// Package grpcserver is the agent's gRPC server: push delivery, over which
// the manager writes and reads a switch. It is a thin layer over
// internal/agent/agent_server, which applies the configuration and which the
// switchlet uses without this package. Removing push delivery removes this
// package; nothing in agent_server may import it, gRPC or pkg/agent/proto.
package grpcserver

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"strconv"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/stats"
	grpcstatus "google.golang.org/grpc/status"

	agentserver "github.com/kubermatic-labs/sonic-operator/internal/agent/agent_server"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/ceiling"
	hp "github.com/kubermatic-labs/sonic-operator/internal/agent/hostproto"
	switchAgent "github.com/kubermatic-labs/sonic-operator/internal/agent/interface"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/transport"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
	"github.com/kubermatic-labs/sonic-operator/internal/artifact"
	pb "github.com/kubermatic-labs/sonic-operator/pkg/agent/proto"
)

var (
	port            = flag.Int("port", 50051, "The server port")
	bindAddress     = flag.String("bind-address", "127.0.0.1", "The server bind address")
	tlsCertFile     = flag.String("tls-cert-file", "", "Required PEM server certificate file")
	tlsKeyFile      = flag.String("tls-key-file", "", "Required PEM server private key file")
	tlsClientCAFile = flag.String("tls-client-ca-file", "", "Required PEM CA bundle trusted to issue client certificates")
)

// proxyServer is the gRPC service of the switch agent. The handlers the
// switchlet uses too are in server; the others exist only for push delivery.
type proxyServer struct {
	pb.UnimplementedSwitchAgentServiceServer

	SwitchAgent switchAgent.SwitchAgent
	server      *agentserver.Server
}

// NewProxyServer creates a proxyServer backed by the given SwitchAgent.
// This is exported so tests can instantiate a server with a fake agent.
func NewProxyServer(switchAgentImpl switchAgent.SwitchAgent) pb.SwitchAgentServiceServer {
	return newProxyServer(agentserver.NewProxyServer(switchAgentImpl))
}

func newProxyServer(server *agentserver.Server) *proxyServer {
	return &proxyServer{SwitchAgent: server.SwitchAgent, server: server}
}

// wireError returns err as the gRPC status it stands for.
func wireError(err error) error {
	var call *agentserver.CallError
	if errors.As(err, &call) {
		return grpcstatus.Error(codes.Code(call.Code), call.Message)
	}
	return err
}

// wire is wireError for the result of a handler.
func wire[T any](response T, err error) (T, error) { return response, wireError(err) }

func (s *proxyServer) GetDeviceInfo(ctx context.Context, request *pb.GetDeviceInfoRequest) (*pb.GetDeviceInfoResponse, error) {
	return wire(s.server.GetDeviceInfo(ctx, request))
}

func (s *proxyServer) ListInterfaces(ctx context.Context, request *pb.ListInterfacesRequest) (*pb.ListInterfacesResponse, error) {
	return wire(s.server.ListInterfaces(ctx, request))
}

func (s *proxyServer) ListPorts(ctx context.Context, request *pb.ListPortsRequest) (*pb.ListPortsResponse, error) {
	return wire(s.server.ListPorts(ctx, request))
}

func (s *proxyServer) GetInterface(ctx context.Context, request *pb.GetInterfaceRequest) (*pb.GetInterfaceResponse, error) {
	return wire(s.server.GetInterface(ctx, request))
}

func (s *proxyServer) GetInterfaceNeighbor(ctx context.Context, request *pb.GetInterfaceNeighborRequest) (*pb.GetInterfaceNeighborResponse, error) {
	return wire(s.server.GetInterfaceNeighbor(ctx, request))
}

func (s *proxyServer) GetNetworkResource(ctx context.Context, request *pb.NetworkRequest) (*pb.NetworkResponse, error) {
	return wire(s.server.GetNetworkResource(ctx, request))
}

func (s *proxyServer) EnsureNetworkResource(ctx context.Context, request *pb.NetworkRequest) (*pb.NetworkResponse, error) {
	return wire(s.server.EnsureNetworkResource(ctx, request))
}

func (s *proxyServer) RecoverNetworkResource(ctx context.Context, request *pb.NetworkRequest) (*pb.NetworkResponse, error) {
	return wire(s.server.RecoverNetworkResource(ctx, request))
}

func (s *proxyServer) ApplySwitchConfig(ctx context.Context, request *pb.ApplySwitchConfigRequest) (*pb.ApplySwitchConfigResponse, error) {
	return wire(s.server.ApplySwitchConfig(ctx, request))
}

func (s *proxyServer) SetInterfaceAdminStatus(ctx context.Context, request *pb.SetInterfaceAdminStatusRequest) (*pb.SetInterfaceAdminStatusResponse, error) {
	log.Printf("SetInterfaceAdminStatus called: interface=%s, status=%s", request.GetInterfaceName(), request.GetAdminStatus())

	iface, status := s.SwitchAgent.SetInterfaceAdminStatus(ctx, &agent.Interface{
		TypeMeta: agent.TypeMeta{
			Kind: agent.InterfaceKind,
		},
		Name:        request.GetInterfaceName(),
		AdminStatus: agent.DeviceStatus(request.GetAdminStatus()),
	})

	if status != nil {
		return &pb.SetInterfaceAdminStatusResponse{
			Status: &pb.Status{
				Code:    status.Code,
				Message: status.Message,
			},
		}, nil
	}

	return &pb.SetInterfaceAdminStatusResponse{
		Status: &pb.Status{
			Code:    0,
			Message: "Success",
		},
		Interface: &pb.Interface{
			Name:                     iface.Name,
			NativeName:               iface.NativeName,
			MacAddress:               "",
			OperationalStatus:        string(iface.OperationStatus),
			AdminStatus:              string(iface.AdminStatus),
			AdminPersistenceVerified: iface.AdminPersistenceVerified,
		},
	}, nil
}

func (s *proxyServer) SetInterfaceAliasName(ctx context.Context, request *pb.SetInterfaceAliasNameRequest) (*pb.SetInterfaceAliasNameResponse, error) {
	log.Printf("SetInterfaceAliasName called: interface=%s, alias=%s", request.GetInterfaceName(), request.GetAliasName())

	iface, status := s.SwitchAgent.SetInterfaceAliasName(ctx, &agent.Interface{
		TypeMeta: agent.TypeMeta{
			Kind: agent.InterfaceKind,
		},
		Name:      request.GetInterfaceName(),
		AliasName: request.GetAliasName(),
	})

	if status != nil {
		return &pb.SetInterfaceAliasNameResponse{
			Status: &pb.Status{
				Code:    status.Code,
				Message: status.Message,
			},
		}, nil
	}

	return &pb.SetInterfaceAliasNameResponse{
		Status: &pb.Status{
			Code:    0,
			Message: "Success",
		},
		Interface: &pb.Interface{
			Name:              iface.Name,
			AliasName:         iface.AliasName,
			NativeName:        iface.GetNativeName(),
			MacAddress:        "",
			OperationalStatus: string(iface.OperationStatus),
			AdminStatus:       string(iface.AdminStatus),
		},
	}, nil
}

func (s *proxyServer) SaveConfig(ctx context.Context, request *pb.SaveConfigRequest) (*pb.SaveConfigResponse, error) {
	log.Printf("SaveConfig called")

	status := s.SwitchAgent.SaveConfig(ctx)
	if status != nil {
		return &pb.SaveConfigResponse{
			Status: &pb.Status{
				Code:    status.Code,
				Message: fmt.Sprintf("failed to save config: %v", status.Message),
			},
		}, nil
	}

	return &pb.SaveConfigResponse{
		Status: &pb.Status{
			Code:    0,
			Message: "Success",
		},
	}, nil
}

func readOnlyInterceptor(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
	if !rpcReadOnly[info.FullMethod] {
		return nil, grpcstatus.Error(codes.PermissionDenied, "agent is read-only (local write ceiling observe-only): RPC is not allowed")
	}
	return handler(ctx, req)
}

// ceilingWriteGate enforces the write gates of the local write ceiling before
// any write handler runs.
func ceilingWriteGate(c ceiling.Ceiling) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		switch info.FullMethod {
		case pb.SwitchAgentService_EnsureNetworkResource_FullMethodName, pb.SwitchAgentService_RecoverNetworkResource_FullMethodName:
			r, _ := req.(*pb.NetworkRequest)
			if err := agentserver.AdmitNetworkWrite(c, r); err != nil {
				return nil, wireError(err)
			}
		case pb.SwitchAgentService_ApplySwitchConfig_FullMethodName:
			r, _ := req.(*pb.ApplySwitchConfigRequest)
			if err := agentserver.AdmitSwitchConfig(c, r); err != nil {
				return nil, wireError(err)
			}
		case pb.SwitchAgentService_ReconcileVLANAuthority_FullMethodName, pb.SwitchAgentService_ReleaseVLANAuthority_FullMethodName:
			if !c.Allows(ceiling.AuthoritativeVLANs) || c.ObserveOnly() {
				return nil, grpcstatus.Error(codes.PermissionDenied, "authoritative VLANs require the authoritative-vlans group in the local write ceiling (deprecated: --allow-authoritative-vlans=true and --read-only=false)")
			}
		case pb.SwitchAgentService_ReconcilePortBreakout_FullMethodName:
			if !c.Allows(ceiling.Breakout) || c.ObserveOnly() {
				return nil, grpcstatus.Error(codes.PermissionDenied, "port breakout requires the breakout group in the local write ceiling (deprecated: --allow-breakout=true and --read-only=false)")
			}
		case pb.SwitchAgentService_SetInterfaceAdminStatus_FullMethodName, pb.SwitchAgentService_SetInterfaceAliasName_FullMethodName,
			pb.SwitchAgentService_SaveConfig_FullMethodName, pb.SwitchAgentService_EnsureVLAN_FullMethodName:
			// The deprecated --read-only=false permitted these.
			if !c.Allows(ceiling.Base) {
				return nil, grpcstatus.Errorf(codes.PermissionDenied, "outside the local write ceiling (%s): requires group %s", c, ceiling.Base)
			}
		}
		return handler(ctx, req)
	}
}

// newGRPCServerWithCeiling builds the server whose write gates enforce the
// local write ceiling c. An observe-only ceiling serves only read RPCs.
func newGRPCServerWithCeiling(certFile, keyFile, clientCAFile string, c ceiling.Ceiling, switchletMode bool) (*grpc.Server, *transport.LoadedTLS, error) {
	tlsConfig, proof, err := transport.LoadTLSConfigWithEvidence(certFile, keyFile, clientCAFile)
	if err != nil {
		return nil, nil, err
	}
	tlsConfig.ClientCAs = tlsConfig.RootCAs
	tlsConfig.RootCAs = nil
	tlsConfig.ClientAuth = tls.RequireAndVerifyClientCert
	admission := newArtifactAdmission()
	opts := append([]grpc.ServerOption{grpc.Creds(credentials.NewTLS(tlsConfig)), grpc.MaxRecvMsgSize(4 << 20), grpc.InTapHandle(admission.tap), grpc.StatsHandler(combinedStats{handlers: []stats.Handler{hostConnectionStats{}, admission}})},
		writeGateOptions(c, switchletMode)...)
	return grpc.NewServer(opts...), proof, nil
}

// writeGateOptions are the server's interceptors: the switchlet guard when
// the agent runs as switchlet, the write gates of the local write ceiling c,
// and in observe-only mode the read-only interceptor.
func writeGateOptions(c ceiling.Ceiling, switchletMode bool) []grpc.ServerOption {
	var opts []grpc.ServerOption
	if switchletMode {
		opts = append(opts, grpc.ChainUnaryInterceptor(switchletGuard), grpc.ChainStreamInterceptor(switchletStreamGuard))
	}
	opts = append(opts, grpc.ChainUnaryInterceptor(ceilingWriteGate(c)))
	if c.ObserveOnly() {
		opts = append(opts, grpc.ChainUnaryInterceptor(readOnlyInterceptor),
			// Streaming RPCs, including reflection, and unknown methods are rejected.
			grpc.StreamInterceptor(func(any, grpc.ServerStream, *grpc.StreamServerInfo, grpc.StreamHandler) error {
				return grpcstatus.Error(codes.PermissionDenied, "agent is read-only (local write ceiling observe-only): streaming RPCs are not allowed")
			}),
			grpc.UnknownServiceHandler(func(any, grpc.ServerStream) error {
				return grpcstatus.Error(codes.PermissionDenied, "agent is read-only (local write ceiling observe-only): unknown RPC is not allowed")
			}),
		)
	}
	return opts
}

// frontend is the agent's gRPC server.
type frontend struct {
	grpc   *grpc.Server
	writes ceiling.Ceiling
}

// Open validates the TLS configuration and builds the gRPC server. A
// switchlet needs none: it serves one only when it is given a server
// certificate, and Open returns nil otherwise.
func Open(writes ceiling.Ceiling, switchletMode bool) agentserver.Frontend {
	if switchletMode && *tlsCertFile == "" {
		return nil
	}
	// Validate security configuration before opening a listener or contacting the backend.
	s, proof, err := newGRPCServerWithCeiling(*tlsCertFile, *tlsKeyFile, *tlsClientCAFile, writes, switchletMode)
	if err != nil {
		log.Fatalf("invalid agent TLS configuration: %v", err)
	}
	if err := transport.PublishLoadedTLS(transport.LoadedTLSPath, proof); err != nil {
		log.Fatal("cannot publish process-bound TLS load evidence")
	}
	return &frontend{grpc: s, writes: writes}
}

// Register implements agentserver.Frontend.
func (f *frontend) Register(server *agentserver.Server, hosts *agentserver.HostEngines) {
	pb.RegisterSwitchAgentServiceServer(f.grpc, newProxyServer(server))
	hp.RegisterHostServiceServer(f.grpc, &hostServer{engine: hosts.Engine, writes: f.writes.Allows(ceiling.Host)})
	pb.RegisterArtifactServiceServer(f.grpc, &artifactServer{allow: f.writes.Allows(ceiling.Artifacts), execute: artifact.SupervisorRequest})
}

// Serve implements agentserver.Frontend.
func (f *frontend) Serve() {
	lis, err := net.Listen("tcp", net.JoinHostPort(*bindAddress, strconv.Itoa(*port)))
	if err != nil {
		log.Fatalf("failed to listen: %v", err)
	}
	defer func() { _ = lis.Close() }()

	log.Printf("gRPC server listening at %v", lis.Addr())
	if err := f.grpc.Serve(lis); err != nil {
		log.Fatalf("failed to serve: %v", err)
	}
}

// Stop implements agentserver.Frontend.
func (f *frontend) Stop() { f.grpc.Stop() }
