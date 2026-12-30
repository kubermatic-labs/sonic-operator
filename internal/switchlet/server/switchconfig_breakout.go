// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	swerrors "github.com/kubermatic-labs/sonic-operator/internal/switchlet/errors"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/sonic"
	pb "github.com/kubermatic-labs/sonic-operator/internal/switchlet/switchletpb"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn"
	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
)

// portBreakoutBackend reads and changes the breakout of ports. It changes one
// only as the breakout table group of a transaction.
type portBreakoutBackend interface {
	ChangedPortBreakouts(context.Context, []swtypes.PortBreakoutRequest) ([]string, error)
	ObservePortBreakout(context.Context, swtypes.PortBreakoutRequest) (*swtypes.NetworkResult, error)
	ApplyPortBreakout(context.Context) error
	VerifyPortBreakout(context.Context) error
}

var _ portBreakoutBackend = (*sonic.SonicBackend)(nil)

var errNoBreakouts = errors.New("the backend does not support port breakouts")

// breakoutRequests returns the port breakouts of a generation.
func breakoutRequests(request *pb.ApplySwitchConfigRequest) ([]swtypes.PortBreakoutRequest, error) {
	var out []swtypes.PortBreakoutRequest
	for _, e := range request.GetEntries() {
		if n := e.GetNetwork(); n.GetKind() == swtypes.KindBreakout {
			r, err := swtypes.DecodePortBreakout(n.GetSpecJson())
			if err != nil {
				return nil, fmt.Errorf("%s: %w", e.GetSource(), err)
			}
			out = append(out, r)
		}
	}
	return out, nil
}

// breakoutResource observes a Breakout entry. It never writes, whatever the
// operation: a changed breakout is a transaction of its own (startsBreakout),
// and in every other generation the ports must have their mode already.
func (s *proxyServer) breakoutResource(ctx context.Context, network *pb.NetworkRequest) (*pb.NetworkResponse, error) {
	r, err := swtypes.DecodePortBreakout(network.GetSpecJson())
	if err != nil {
		return nil, callError(CodeInvalidArgument, err.Error())
	}
	backend, ok := s.SwitchBackend.(portBreakoutBackend)
	if !ok {
		return nil, callError(CodeUnimplemented, "backend does not support port breakouts")
	}
	result, err := backend.ObservePortBreakout(ctx, r)
	if err != nil {
		return networkResponse(nil, &swtypes.Status{Code: swerrors.SERVER_ERROR, Message: err.Error()})
	}
	return networkResponse(result, nil)
}

// startsBreakout reports whether request is a transaction that breaks a port
// out: one of its Breakout entries asks for another mode than the switch has,
// or its transaction in flight does. An error means that nothing of the
// generation may be applied now, and why.
//
// Such a generation changes nothing else. Its transaction writes only the
// breakout, so everything else in it must be on the switch already.
func (s *proxyServer) startsBreakout(ctx context.Context, request *pb.ApplySwitchConfigRequest, round *ownershipRound) (bool, error) {
	requests, err := breakoutRequests(request)
	if err != nil || len(requests) == 0 {
		return false, err
	}
	st, err := s.transactions.Status(ctx)
	if err != nil {
		return false, err
	}
	if st.Entry != nil && st.Entry.Phase == txn.PhaseRollingBack {
		// Only the engine knows why the rollback is not done. It goes on with
		// it, as it does for every other generation, and reports what stops it.
		if _, err := s.transactions.Expire(ctx); err != nil {
			return false, fmt.Errorf("previous rollback still incomplete: %w", err)
		}
		if st, err = s.transactions.Status(ctx); err != nil {
			return false, err
		}
	}
	generation := txn.Generation{UID: request.GetSwitchConfigUid(), Number: request.GetGeneration()}
	if ent := st.Entry; ent != nil {
		if ent.Phase != txn.PhaseVerified || !ent.Generation.SameNumber(generation) {
			return false, fmt.Errorf("transaction %s of generation %s is not finished (phase %s), and a generation with port breakouts starts only after it; nothing was changed", ent.ID, ent.Generation, ent.Phase)
		}
		return slices.Contains(ent.Groups, sonic.BreakoutTableGroup), nil
	}
	if st.Failed != nil && st.Failed.Generation.SameNumber(generation) {
		return false, nil // The engine answers with the reason of the rollback.
	}
	backend, ok := s.SwitchBackend.(portBreakoutBackend)
	if !ok {
		return false, errNoBreakouts
	}
	changed, err := backend.ChangedPortBreakouts(ctx, requests)
	if err != nil {
		return false, fmt.Errorf("the port breakouts cannot be checked: %w; nothing was changed", err)
	}
	if len(changed) == 0 {
		// The mode of a port and its ports can disagree, after a change by
		// hand. Verification would only roll the generation back.
		if differ := s.entriesNotInPlace(ctx, request, func(e *pb.SwitchConfigEntry) bool { return e.GetNetwork().GetKind() == swtypes.KindBreakout }); len(differ) > 0 {
			return false, fmt.Errorf("%s; nothing was changed", shorten(differ))
		}
		return false, nil
	}
	if differ := s.changesBesides(ctx, request, round, changed); len(differ) > 0 {
		return false, fmt.Errorf("the breakout of %s needs a generation that changes nothing else, but %s. Take the breakout back until the switch has applied the rest, or take back the rest; nothing was changed", strings.Join(changed, ", "), shorten(differ))
	}
	return true, nil
}

// changesBesides lists what a generation changes besides the breakout of the
// ports changed.
func (s *proxyServer) changesBesides(ctx context.Context, request *pb.ApplySwitchConfigRequest, round *ownershipRound, changed []string) []string {
	var out []string
	if round != nil {
		if !round.known {
			return []string{"the switch lost its record of owned configuration, so it is not known what this one drops; confirm the claims in a generation without the breakout first"}
		}
		for _, claim := range round.removed {
			out = append(out, "it drops "+claim)
		}
	}
	differ := s.entriesNotInPlace(ctx, request, func(e *pb.SwitchConfigEntry) bool {
		n := e.GetNetwork()
		if n.GetKind() == swtypes.KindBreakout {
			r, err := swtypes.DecodePortBreakout(n.GetSpecJson())
			return err != nil || !slices.Contains(changed, r.Port)
		}
		if round != nil && !slices.Contains(round.previous, swtypes.ClaimID(n.GetKind(), n.GetOwnerId())) {
			// Not applied yet, even if the switch happens to have it.
			out = append(out, "it adds "+e.GetSource())
			return false
		}
		return true
	})
	return append(out, differ...)
}

// entriesNotInPlace reads the entries of request that check selects and lists
// those the switch does not have as requested.
func (s *proxyServer) entriesNotInPlace(ctx context.Context, request *pb.ApplySwitchConfigRequest, check func(*pb.SwitchConfigEntry) bool) []string {
	var out []string
	ctx = sonic.WithSharedReads(ctx)
	resource, _ := s.generationResources(ctx, request, "get", generationGroups(request), nil)
	for i, e := range request.GetEntries() {
		if !check(e) {
			continue
		}
		response, err := resource(i)
		if err == nil && response.GetStatus().GetCode() != 0 {
			err = errors.New(response.GetStatus().GetMessage())
		}
		switch {
		case err != nil:
			out = append(out, fmt.Sprintf("%s cannot be read (%v)", e.GetSource(), err))
		case !response.GetResult().GetConfigurationVerified():
			message := "the switch does not have " + e.GetSource() + " as requested"
			if m := response.GetResult().GetMessage(); m != "" {
				message += " (" + m + ")"
			}
			out = append(out, message)
		}
	}
	return out
}

func shorten(list []string) string {
	const shown = 5
	if len(list) > shown {
		list = append(slices.Clone(list[:shown]), fmt.Sprintf("and %d more", len(list)-shown))
	}
	return strings.Join(list, "; ")
}

// transactionPlan is the plan of a validated request, and the context of its
// snapshots.
func (s *proxyServer) transactionPlan(ctx context.Context, request *pb.ApplySwitchConfigRequest, digest string, round *ownershipRound, applied, verified **pb.ApplySwitchConfigResponse) (context.Context, txn.Plan, error) {
	ctx = withHostCandidates(ctx, request)
	breakout, err := s.startsBreakout(ctx, request, round)
	if err != nil {
		return ctx, txn.Plan{}, err
	}
	if !breakout {
		return ctx, s.switchConfigPlan(request, digest, round, applied, verified), nil
	}
	requests, err := breakoutRequests(request)
	return sonic.WithPortBreakouts(ctx, requests), s.breakoutPlan(request, digest, verified), err
}

// breakoutPlan is the transaction plan of a generation that breaks a port out.
// It writes the breakout and nothing else, and verifies the whole generation.
func (s *proxyServer) breakoutPlan(request *pb.ApplySwitchConfigRequest, digest string, verified **pb.ApplySwitchConfigResponse) txn.Plan {
	backend, ok := s.SwitchBackend.(portBreakoutBackend)
	return txn.Plan{
		Generation: txn.Generation{UID: request.GetSwitchConfigUid(), Number: request.GetGeneration(), Digest: digest},
		// The network group comes first: it saves the configuration, and its
		// Restore, which saves again if that is needed, runs last.
		Groups: []string{sonic.NetworkTableGroup, sonic.BreakoutTableGroup},
		Apply: func(ctx context.Context) error {
			if !ok {
				return errNoBreakouts
			}
			s.baselines.set(digest, s.observeBaseline(ctx, request))
			return backend.ApplyPortBreakout(ctx)
		},
		Verify: func(ctx context.Context) error {
			if !ok {
				return errNoBreakouts
			}
			if err := backend.VerifyPortBreakout(ctx); err != nil {
				return err
			}
			var err error
			*verified, err = s.verifyGeneration(ctx, request, s.baselines.get(digest))
			return err
		},
	}
}
