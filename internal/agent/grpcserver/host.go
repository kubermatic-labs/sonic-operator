// SPDX-License-Identifier: Apache-2.0
package grpcserver

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"time"

	agentserver "github.com/kubermatic-labs/sonic-operator/internal/agent/agent_server"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/host"
	hp "github.com/kubermatic-labs/sonic-operator/internal/agent/hostproto"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/stats"
	"google.golang.org/grpc/status"
)

type hostConnectionStats struct{}

func (hostConnectionStats) TagConn(ctx context.Context, _ *stats.ConnTagInfo) context.Context {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic("crypto/rand unavailable")
	}
	return agentserver.WithConnection(ctx, hex.EncodeToString(b))
}
func (hostConnectionStats) HandleConn(context.Context, stats.ConnStats) {}
func (hostConnectionStats) TagRPC(ctx context.Context, _ *stats.RPCTagInfo) context.Context {
	return ctx
}
func (hostConnectionStats) HandleRPC(context.Context, stats.RPCStats) {}

type hostServer struct {
	hp.UnimplementedHostServiceServer
	engine func(context.Context) (*host.Engine, error)
	writes bool
}

func hostResponse(r host.Result) *hp.HostResult {
	return &hp.HostResult{ConfigurationVerified: r.ConfigurationVerified, RuntimeVerified: r.RuntimeVerified, PersistenceVerified: r.PersistenceVerified, GatewayVerified: r.GatewayVerified, Recovery: r.Recovery, Transaction: r.Transaction, Challenge: r.Challenge, Owner: r.Owner}
}
func hostError(e error) error {
	if e == nil {
		return nil
	}
	code := codes.FailedPrecondition
	if errors.Is(e, host.ErrInvalid) {
		code = codes.InvalidArgument
	}
	if errors.Is(e, host.ErrConflict) {
		code = codes.AlreadyExists
	}
	return status.Error(code, "typed host operation could not be verified")
}
func (s *hostServer) Get(ctx context.Context, q *hp.HostRequest) (*hp.HostResult, error) {
	r, e := host.DecodeRequest(q.GetConfigurationJson())
	if e != nil {
		return nil, hostError(e)
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	engine, err := s.engine(ctx)
	if err != nil {
		return nil, status.Error(codes.Unimplemented, "host recovery storage is not configured")
	}
	out, e := engine.Get(ctx, r, agentserver.Connection(ctx))
	if e != nil {
		return nil, hostError(e)
	}
	return hostResponse(out), nil
}
func (s *hostServer) Ensure(ctx context.Context, q *hp.HostRequest) (*hp.HostResult, error) {
	if !s.writes {
		return nil, status.Error(codes.PermissionDenied, "host writes require the host group in the local write ceiling (deprecated: --allow-host-config=true and --read-only=false)")
	}
	r, e := host.DecodeRequest(q.GetConfigurationJson())
	if e != nil {
		return nil, hostError(e)
	}
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	engine, err := s.engine(ctx)
	if err != nil {
		return nil, status.Error(codes.FailedPrecondition, "host recovery storage is required")
	}
	out, e := engine.Ensure(ctx, r, agentserver.Connection(ctx))
	if e != nil {
		return nil, hostError(e)
	}
	return hostResponse(out), nil
}
func (s *hostServer) Confirm(ctx context.Context, q *hp.HostConfirmation) (*hp.HostResult, error) {
	if !s.writes {
		return nil, status.Error(codes.PermissionDenied, "host writes require the host group in the local write ceiling (deprecated: --allow-host-config=true and --read-only=false)")
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	engine, err := s.engine(ctx)
	if err != nil {
		return nil, status.Error(codes.FailedPrecondition, "host recovery storage is required")
	}
	if len(q.GetOwner()) > 256 || len(q.GetTarget()) > 256 || len(q.GetTransaction()) != 64 || len(q.GetChallenge()) != 64 {
		return nil, hostError(host.ErrInvalid)
	}
	out, e := engine.Confirm(ctx, host.Confirmation{Owner: q.GetOwner(), Target: q.GetTarget(), Transaction: q.GetTransaction(), Challenge: q.GetChallenge()}, agentserver.Connection(ctx))
	if e != nil {
		return nil, hostError(e)
	}
	return hostResponse(out), nil
}
