// SPDX-License-Identifier: Apache-2.0

package agent_server

import (
	"context"
	"log"

	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
)

// pendingNetworkBackend lists and completes pending network journal records.
type pendingNetworkBackend interface {
	PendingNetworkRequests(context.Context) ([]agent.NetworkRequest, error)
	agent.NetworkRecoveryAgent
}

// completePendingNetwork completes the switch's own pending network journal
// records before a generation that requires the transaction engine. Such a
// generation means the manager leaves recovery of the delivered kinds to the
// switch (--switchconfig-recovery-on-switch), so no controller may come to
// complete a record that a crashed earlier write left behind, for example
// one of an agent that applied without the engine. A pending record would
// otherwise block every later transaction, because the network table group
// refuses to snapshot while one exists.
//
// Each record is completed with its own recorded request through
// RecoverNetworkResource, which only finishes the journaled operation: it
// never applies new desired state, deletes configuration or releases
// ownership. A record whose kind is outside the local write ceiling is left
// pending, as is one whose completion fails; the transaction then refuses as
// before and says which record is pending.
func (s *proxyServer) completePendingNetwork(ctx context.Context) {
	b, ok := s.SwitchAgent.(pendingNetworkBackend)
	if !ok {
		return
	}
	pending, err := b.PendingNetworkRequests(ctx)
	if err != nil {
		log.Printf("list pending network journal records: %v", err)
		return
	}
	for i := range pending {
		r := &pending[i]
		if !s.writes.AllowsNetworkKind(r.Kind) {
			log.Printf("pending network operation %s/%s left pending: its kind is outside the local write ceiling (%s)", r.Kind, r.OwnerID, s.writes)
			continue
		}
		if _, st := b.RecoverNetworkResource(ctx, r); st != nil && st.Code != 0 {
			log.Printf("complete pending network operation %s/%s: %s", r.Kind, r.OwnerID, st.Message)
			continue
		}
		log.Printf("completed pending network operation %s/%s before the transaction", r.Kind, r.OwnerID)
	}
}
