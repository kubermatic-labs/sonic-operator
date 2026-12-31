// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/ceiling"
	swerrors "github.com/kubermatic-labs/sonic-operator/internal/switchlet/errors"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/host"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/sonic"
	pb "github.com/kubermatic-labs/sonic-operator/internal/switchlet/switchletpb"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn"
	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
)

const (
	kindManagement = "Management"
	kindSystem     = "System"
)

// errNoHostEngine: the switchlet keeps no host record (--host-journal-dir), or
// its host installation is not ready.
var errNoHostEngine = errors.New("management and system configuration requires the switchlet's host journal (--host-journal-dir) and a ready host installation")

// hostEntryRequest decodes the host request of a Management or System entry.
// Its kind and owner must be those of the entry.
func hostEntryRequest(network *pb.NetworkRequest) (host.Request, error) {
	q, err := host.DecodeRequest(network.GetSpecJson())
	if err != nil {
		return q, fmt.Errorf("invalid %s request", strings.ToLower(network.GetKind()))
	}
	if q.Kind != network.GetKind() || q.Owner != network.GetOwnerId() {
		return q, fmt.Errorf("the %s request does not match its entry's kind and owner", strings.ToLower(network.GetKind()))
	}
	return q, nil
}

// hostResource runs operation ("ensure" or "get") on a host entry. An
// ensure runs only inside the transaction engine. Errors are fixed strings:
// a host request can carry SNMP credentials.
func (s *proxyServer) hostResource(ctx context.Context, network *pb.NetworkRequest, operation string) (*pb.NetworkResponse, error) {
	q, err := hostEntryRequest(network)
	if err != nil {
		return &pb.NetworkResponse{Status: &pb.Status{Code: swerrors.BAD_REQUEST, Message: err.Error()}}, nil
	}
	engine, err := s.resolveHostEngine(ctx)
	if err != nil || engine == nil {
		return &pb.NetworkResponse{Status: &pb.Status{Code: swerrors.SERVER_ERROR, Message: errNoHostEngine.Error()}}, nil
	}
	var out host.Result
	if operation != "get" {
		out, err = engine.EnsureWithin(ctx, q)
	} else {
		readCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		out, err = engine.Get(readCtx, q, "")
		cancel()
	}
	if err != nil {
		code := uint32(swerrors.SERVER_ERROR)
		if errors.Is(err, host.ErrForeign) {
			code = swerrors.ALREADY_EXISTS
		}
		return &pb.NetworkResponse{Status: &pb.Status{Code: code, Message: hostEntryError(q, err)}}, nil
	}
	return &pb.NetworkResponse{Status: &pb.Status{}, Result: hostNetworkResult(q, out)}, nil
}

// resolveHostEngine returns the host engine, or errNoHostEngine.
func (s *proxyServer) resolveHostEngine(ctx context.Context) (*host.Engine, error) {
	resolve := s.hostEngine.Load()
	if resolve == nil {
		return nil, errNoHostEngine
	}
	return (*resolve)(ctx)
}

// hostEntryError returns the message of a failed host entry. The errors of
// EnsureWithin name what failed and never carry a value; others are reduced
// to their class.
func hostEntryError(q host.Request, err error) string {
	kind := strings.ToLower(q.Kind)
	switch {
	case errors.Is(err, host.ErrTransactionRequired):
		return err.Error()
	case errors.Is(err, host.ErrInvalid):
		return fmt.Sprintf("invalid %s request", kind)
	case errors.Is(err, host.ErrConflict), errors.Is(err, host.ErrNative), errors.Is(err, host.ErrForeign):
		return err.Error()
	case errors.Is(err, host.ErrStorage):
		return "the host record is not usable (--host-journal-dir)"
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return fmt.Sprintf("the %s operation did not finish in time", kind)
	}
	return fmt.Sprintf("the %s operation failed", kind)
}

// hostNetworkResult maps the host result onto a network result. Runtime
// includes the gateway check of a management change.
func hostNetworkResult(q host.Request, r host.Result) *pb.NetworkResult {
	out := &pb.NetworkResult{Exists: r.ConfigurationVerified, ConfigurationVerified: r.ConfigurationVerified, RuntimeVerified: r.RuntimeVerified && r.GatewayVerified, PersistenceVerified: r.PersistenceVerified}
	if r.Owner != "" && r.Owner != q.Owner {
		out.Message = "claimed by another object"
		out.Exists, out.ConfigurationVerified = false, false
		return out
	}
	var missing []string
	for _, c := range []struct {
		ok   bool
		what string
	}{{r.ConfigurationVerified, "configuration"}, {r.RuntimeVerified, "runtime"}, {r.GatewayVerified, "gateway"}, {r.PersistenceVerified, "saved configuration"}} {
		if !c.ok {
			missing = append(missing, c.what)
		}
	}
	if len(missing) > 0 {
		out.Message = "not verified: " + strings.Join(missing, ", ")
	}
	return out
}

// hostTableGroups returns the table groups a request writes, or whose claim
// round releases, besides the network group, which every plan lists first: its
// Restore runs last and saves the restored configuration when the saved one
// changed.
func hostTableGroups(request *pb.ApplySwitchConfigRequest, round *ownershipRound) []string {
	var management, services, system bool
	if round != nil {
		for _, c := range round.hostReleases {
			management = management || c.Kind == kindManagement
			system = system || c.Kind == kindSystem
		}
	}
	for _, e := range request.GetEntries() {
		switch kind := e.GetNetwork().GetKind(); {
		case kind == kindManagement:
			management = true
		case swtypes.HostKind(kind):
			system = true
			if q, err := hostEntryRequest(e.GetNetwork()); err == nil {
				services = services || host.WritesServices(q)
			}
		}
	}
	var out []string
	// A rollback restores the groups in reverse: whether SONiC takes the DNS
	// servers from DHCP depends on the restored management addresses.
	if services {
		out = append(out, host.ServicesTableGroup)
	}
	if management {
		out = append(out, host.ManagementTableGroup)
	}
	if system {
		out = append(out, host.SystemTableGroup)
	}
	return out
}

// withHostCandidates records the management and system configuration of the
// request in ctx for the snapshots of the host table groups.
func withHostCandidates(ctx context.Context, request *pb.ApplySwitchConfigRequest) context.Context {
	for _, e := range request.GetEntries() {
		if !swtypes.HostKind(e.GetNetwork().GetKind()) {
			continue
		}
		q, err := hostEntryRequest(e.GetNetwork())
		switch {
		case err != nil:
		case q.Management != nil:
			ctx = host.WithManagementCandidate(ctx, *q.Management)
		case q.System != nil:
			ctx = host.WithSystemCandidate(ctx, q)
		}
	}
	return ctx
}

// lazyHostGroup is a host table group whose host engine is resolved when it
// is used: the engine is opened after the transaction engine, and in the
// fleet layout only once the host installation is ready.
type lazyHostGroup struct {
	name     string
	deadline time.Duration
	engine   func(context.Context) (*host.Engine, error)
}

func (g *lazyHostGroup) Name() string            { return g.name }
func (g *lazyHostGroup) Deadline() time.Duration { return g.deadline }

func (g *lazyHostGroup) group(ctx context.Context) (txn.Group, error) {
	if g.engine == nil {
		return nil, errNoHostEngine
	}
	e, err := g.engine(ctx)
	if err != nil || e == nil {
		return nil, fmt.Errorf("%w: %v", errNoHostEngine, err)
	}
	groups, err := e.TransactionGroups()
	if err != nil {
		return nil, err
	}
	for _, group := range groups {
		if group.Name() == g.name {
			return group, nil
		}
	}
	return nil, fmt.Errorf("no host table group %q", g.name)
}

func (g *lazyHostGroup) Snapshot(ctx context.Context) ([]byte, error) {
	group, err := g.group(ctx)
	if err != nil {
		return nil, err
	}
	return group.Snapshot(ctx)
}

func (g *lazyHostGroup) Persist(ctx context.Context) error {
	group, err := g.group(ctx)
	if err != nil {
		return err
	}
	return group.Persist(ctx)
}

func (g *lazyHostGroup) Restore(ctx context.Context, data []byte) error {
	group, err := g.group(ctx)
	if err != nil {
		return err
	}
	return group.Restore(ctx, data)
}

// hostTransactionGroups returns the management, system and system-services table groups,
// resolved through engine.
func hostTransactionGroups(engine func(context.Context) (*host.Engine, error)) []txn.Group {
	return []txn.Group{
		&lazyHostGroup{name: host.ManagementTableGroup, deadline: host.ManagementDeadline, engine: engine},
		&lazyHostGroup{name: host.SystemTableGroup, deadline: host.SystemDeadline, engine: engine},
		&lazyHostGroup{name: host.ServicesTableGroup, deadline: host.SystemDeadline, engine: engine},
	}
}

// planGroups returns the table groups of a request, network first. The group of
// a host claim that round releases is among them, so that a rollback, also by
// the watchdog, restores the claim.
func planGroups(request *pb.ApplySwitchConfigRequest, round *ownershipRound) []string {
	return append([]string{sonic.NetworkTableGroup}, hostTableGroups(request, round)...)
}

// hostReleaseTimeout bounds prepareHostRelease, which runs before the
// transaction and its deadline.
const hostReleaseTimeout = 30 * time.Second

// prepareHostRelease selects the claims of the switch's host record that the
// generation drops. Its transaction releases them, so that an object created
// later is a first claim and does not replace what somebody changed on the
// switch meanwhile. The settings stay.
//
// The host record itself is compared, not the ownership record: that also finds
// a claim that an earlier generation dropped and could not release, or dropped
// under a release that kept it. A kind that the generation claims, for whatever
// owner, is left alone, and so is an owner the switchlet did not derive: the
// next object is then refused as claimed by another object.
//
// A claim that cannot be released now stays, and does not hold up the
// generation, which writes no host settings.
//
// A transaction that passed its deadline, or whose rollback is not done, is
// rolled back first, as Apply would do next: its rollback can restore a claim
// that it had released. If that fails, Apply tries it again and reports why.
func (s *proxyServer) prepareHostRelease(ctx context.Context, request *pb.ApplySwitchConfigRequest, round *ownershipRound) {
	dropped := s.droppedHostClaims(request, round)
	if dropped == nil {
		return
	}
	if _, err := s.transactions.Expire(ctx); err != nil {
		log.Printf("generation %d: the previous transaction could not be rolled back yet: %v", request.GetGeneration(), err)
	}
	ctx, cancel := context.WithTimeout(ctx, hostReleaseTimeout)
	defer cancel()
	engine, err := s.resolveHostEngine(ctx)
	if err == nil {
		round.hostReleases, err = engine.ReleasableClaims(ctx, dropped)
	}
	if err != nil {
		log.Printf("generation %d has no management or no system settings, and the switch may still hold the claim of an earlier generation, which could not be released: %v. Until a later generation releases it, a new object replaces these settings without a check", request.GetGeneration(), err)
	}
}

// droppedHostClaims selects the claims of the host record that request drops,
// or returns nil if this switchlet releases none for it.
func (s *proxyServer) droppedHostClaims(request *pb.ApplySwitchConfigRequest, round *ownershipRound) func(host.Claim) bool {
	if round == nil || round.state() != swtypes.OwnershipKnown || s.hostEngine.Load() == nil || !s.writes.Allows(ceiling.Host) {
		return nil
	}
	claimed := map[string]bool{}
	for _, c := range request.GetOwnership().GetClaims() {
		kind, _, _ := strings.Cut(c, "/")
		claimed[kind] = true
	}
	if claimed[kindManagement] && claimed[kindSystem] {
		return nil
	}
	return func(c host.Claim) bool { return !claimed[c.Kind] && swtypes.IsSwitchletOwner(c.Owner) }
}

// logKeptHostClaims logs the host claims that an applied generation drops and
// the switch still holds. They were not releasable, a breakout generation
// releases none, or a rollback restored them after prepareHostRelease looked.
func (s *proxyServer) logKeptHostClaims(ctx context.Context, request *pb.ApplySwitchConfigRequest, round *ownershipRound) {
	dropped := s.droppedHostClaims(request, round)
	if dropped == nil {
		return
	}
	engine, err := s.resolveHostEngine(ctx)
	if err != nil {
		return // Without the engine nothing can be read; prepareHostRelease logged it.
	}
	held, err := engine.Claims(ctx)
	if err != nil {
		log.Printf("generation %d is applied, but whether the switch still holds a claim of host settings that it drops is unknown: %v", request.GetGeneration(), err)
		return
	}
	for _, c := range held {
		if dropped(c) {
			log.Printf("generation %d is applied without %s settings, but the switch still holds the claim %s/%s. The next generation without these settings tries to release it. Until it is released, a new object replaces them without a check", request.GetGeneration(), strings.ToLower(c.Kind), c.Kind, c.Owner)
		}
	}
}

// releaseHostClaims releases claims within the transaction.
func (s *proxyServer) releaseHostClaims(ctx context.Context, claims []host.Claim) error {
	if len(claims) == 0 {
		return nil
	}
	engine, err := s.resolveHostEngine(ctx)
	if err != nil {
		return fmt.Errorf("%w: %w", errNoHostEngine, err)
	}
	for _, c := range claims {
		if err := engine.ReleaseWithin(ctx, c); err != nil {
			return fmt.Errorf("release the claim of the %s settings: %w", strings.ToLower(c.Kind), err)
		}
	}
	return nil
}

// writesHost reports whether a generation contains a host entry.
func writesHost(request *pb.ApplySwitchConfigRequest) bool {
	for _, e := range request.GetEntries() {
		if swtypes.HostKind(e.GetNetwork().GetKind()) {
			return true
		}
	}
	return false
}
