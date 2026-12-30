// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	swerrors "github.com/kubermatic-labs/sonic-operator/internal/switchlet/errors"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/peerstaging"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/sonic"
	pb "github.com/kubermatic-labs/sonic-operator/internal/switchlet/switchletpb"
	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
	"google.golang.org/protobuf/proto"
)

// bgpStateBackend reads which BGP peers the switch has.
type bgpStateBackend interface {
	BGPState(context.Context) (*swtypes.BGPState, error)
}

// applyGeneration writes every entry of a generation, inside its
// transaction. Nobody sends the generation again step by step, so it enables
// peers without a session last, once the rest of the generation is in effect
// (package peerstaging).
func (s *proxyServer) applyGeneration(ctx context.Context, request *pb.ApplySwitchConfigRequest, baseline runtimeBaseline) *pb.ApplySwitchConfigResponse {
	ctx = sonic.WithSharedIdentity(ctx)
	plan, err := s.planPeerStaging(ctx, request)
	if err != nil {
		var refused *peerstaging.RefusedError
		if !errors.As(err, &refused) {
			return switchConfigNotAttempted(request, "reading the BGP peers of the switch: "+err.Error())
		}
		source := request.GetEntries()[refused.Index].GetSource()
		out := switchConfigNotAttempted(request, source+" was refused")
		out.Status = &pb.Status{Code: swerrors.BAD_REQUEST, Message: fmt.Sprintf("%s refused: %s", source, refused.Message)}
		r := out.GetResults()[refused.Index]
		r.Attempted, r.Status = true, &pb.Status{Code: swerrors.BAD_REQUEST, Message: refused.Message}
		return out
	}
	if plan == nil {
		return s.dispatchSwitchConfig(ctx, request)
	}
	out := &pb.ApplySwitchConfigResponse{Status: &pb.Status{}, Generation: request.GetGeneration(), Results: make([]*pb.SwitchConfigEntryResult, len(request.GetEntries()))}
	if !s.dispatchSteps(ctx, request, plan.First, out) || len(plan.Enable) == 0 {
		return out
	}
	staged := proto.Clone(request).(*pb.ApplySwitchConfigRequest)
	for i, spec := range plan.Staged {
		staged.GetEntries()[i].Network.SpecJson = spec
	}
	if verified, err := s.verifyGeneration(ctx, staged, baseline, func(verified *pb.ApplySwitchConfigResponse) error {
		return requireInEffect(verified, plan.InEffect)
	}); err != nil {
		out.Status = &pb.Status{Code: swerrors.SERVER_ERROR, Message: "no BGP or EVPN peer was enabled, because the rest of the generation is not in effect: " + notInEffect(verified, plan.InEffect, err).Error()}
		return out
	}
	for _, run := range plan.Enable {
		if !s.dispatchSteps(sonic.WithSharedReads(ctx), request, run, out) {
			return out
		}
	}
	return out
}

func (s *proxyServer) planPeerStaging(ctx context.Context, request *pb.ApplySwitchConfigRequest) (*peerstaging.Plan, error) {
	backend, ok := s.SwitchBackend.(bgpStateBackend)
	entries := make([]*swtypes.NetworkRequest, 0, len(request.GetEntries()))
	for _, e := range request.GetEntries() {
		entries = append(entries, &swtypes.NetworkRequest{Kind: e.GetNetwork().GetKind(), OwnerID: e.GetNetwork().GetOwnerId(), Spec: e.GetNetwork().GetSpecJson()})
	}
	if !ok || !peerstaging.Relevant(entries) {
		return nil, nil
	}
	state, err := backend.BGPState(ctx)
	if err != nil {
		return nil, err
	}
	return peerstaging.New(entries, state)
}

// dispatchSteps writes steps, puts the results into out by the index of
// their entry and reports whether all of them succeeded. A failed result is
// not replaced by a later one of the same entry.
func (s *proxyServer) dispatchSteps(ctx context.Context, request *pb.ApplySwitchConfigRequest, steps []peerstaging.Step, out *pb.ApplySwitchConfigResponse) bool {
	part := &pb.ApplySwitchConfigRequest{SwitchConfigUid: request.GetSwitchConfigUid(), Generation: request.GetGeneration(), Ownership: request.GetOwnership(), RequireTransaction: request.GetRequireTransaction()}
	for _, step := range steps {
		entry := proto.Clone(request.GetEntries()[step.Index]).(*pb.SwitchConfigEntry)
		if entry.GetNetwork() != nil {
			entry.Network.SpecJson = step.Spec
		}
		part.Entries = append(part.Entries, entry)
	}
	response := s.dispatchSwitchConfig(ctx, part)
	for n, step := range steps {
		if previous := out.Results[step.Index]; previous == nil || previous.GetStatus().GetCode() == 0 {
			out.Results[step.Index] = response.GetResults()[n]
		}
	}
	out.Status = response.GetStatus()
	return out.GetStatus().GetCode() == 0
}

// maxNotInEffect bounds the entries notInEffect names: the message ends up in
// the status of the SwitchConfig.
const maxNotInEffect = 10

// requireInEffect fails unless the entries are in effect at runtime: FRR
// runs the peers shut down with their complete policy, and the L2VNIs are in
// FRR and in hardware.
func requireInEffect(response *pb.ApplySwitchConfigResponse, entries []int) error {
	return notInEffect(response, entries, nil)
}

// notInEffect names every entry whose verification failed, and those of
// entries that are not in effect at runtime. If there is none, it returns
// other. The number and names of several entries come first: the status cuts
// a long message at its end.
func notInEffect(response *pb.ApplySwitchConfigResponse, entries []int, other error) error {
	var problems, names []string
	for i, r := range response.GetResults() {
		switch {
		case r.GetStatus().GetCode() != 0:
			names = append(names, r.GetSource())
			problems = append(problems, r.GetSource()+": "+r.GetStatus().GetMessage())
		case slices.Contains(entries, i) && !r.GetNetwork().GetRuntimeVerified():
			message := r.GetSource() + ": configured, but not in effect on the switch"
			if why := r.GetNetwork().GetMessage(); why != "" {
				message += ": " + why
			} else if why := observedReason(r.GetNetwork().GetObservedJson()); why != "" {
				message += ": " + why
			}
			names = append(names, r.GetSource())
			problems = append(problems, message)
		}
	}
	n := len(problems)
	switch {
	case n == 0:
		return other
	case n == 1:
		return errors.New(problems[0])
	case n > maxNotInEffect:
		names = append(names[:maxNotInEffect], fmt.Sprintf("and %d more", n-maxNotInEffect))
		problems = problems[:maxNotInEffect]
	}
	return fmt.Errorf("%d entries (%s): %s", n, strings.Join(names, ", "), strings.Join(problems, "; "))
}

// observedReason returns the reason an EVPN observation gives.
func observedReason(observed []byte) string {
	var o struct {
		Reason string `json:"reason"`
	}
	_ = json.Unmarshal(observed, &o)
	return o.Reason
}
