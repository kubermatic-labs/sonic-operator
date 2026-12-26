// SPDX-License-Identifier: Apache-2.0

package agent_server

import (
	"context"
	"errors"
	"fmt"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/ceiling"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet"
)

// mlagCheckBackend checks an MLAG request without writing anything.
type mlagCheckBackend interface {
	CheckMLAG(ctx context.Context, r *agent.NetworkRequest) (reason, message string, err error)
}

// CheckMLAG implements switchlet.MLAGChecker. A section outside the local
// write ceiling is not eligible: released, it would fail the generation.
func (a *switchletApplier) CheckMLAG(ctx context.Context, r *agent.NetworkRequest) (switchlet.MLAGCheck, error) {
	if !a.server.writes.AllowsNetworkKind(r.Kind) {
		return switchlet.MLAGCheck{
			Reason:  api.SwitchConfigMLAGReasonWriteCeiling,
			Message: fmt.Sprintf("MLAG is outside the local write ceiling (%s): add the groups %s and %s to --write-ceiling of the agent", a.server.writes, ceiling.Network, ceiling.Redundancy),
		}, nil
	}
	b, ok := a.server.SwitchAgent.(mlagCheckBackend)
	if !ok {
		return switchlet.MLAGCheck{}, errors.New("the backend cannot check MLAG")
	}
	reason, message, err := b.CheckMLAG(ctx, r)
	return switchlet.MLAGCheck{Reason: reason, Message: message}, err
}
