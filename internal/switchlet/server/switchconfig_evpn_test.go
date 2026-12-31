// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	swerrors "github.com/kubermatic-labs/sonic-operator/internal/switchlet/errors"
	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
)

// evpnBackend records what was deleted when the peers were prepared.
type evpnBackend struct {
	*ownBackend
	refuse error
	// prepared are the deletes made before each preparation.
	prepared [][]string
	entries  int
}

func (b *evpnBackend) PrepareEVPNMappings(_ context.Context, requests []*swtypes.NetworkRequest) error {
	b.prepared = append(b.prepared, slices.Clone(b.deletes))
	b.entries = len(requests)
	return b.refuse
}

// The peers are shut down before a dropped claim is deleted, and a refusal
// deletes and writes nothing.
func TestSwitchConfigPreparesEVPNBeforeDeletes(t *testing.T) {
	s, own, _, _ := ownServer(t)
	b := &evpnBackend{ownBackend: own}
	s.SwitchBackend = b
	apply(t, s, ownedRequest(1, []string{"VRF/a", "VRF/b"}, "a", "b"))
	apply(t, s, ownedRequest(2, []string{"VRF/a"}, "a"))
	if len(b.prepared) != 2 || len(b.prepared[1]) != 0 || b.entries != 1 || !slices.Equal(b.deletes, []string{"VRF/b"}) {
		t.Fatalf("prepared %v with %d entries, deleted %v", b.prepared, b.entries, b.deletes)
	}
	b.refuse = errors.New("a peer is up")
	b.deletes, b.ensured = nil, nil
	out, err := s.ApplySwitchConfig(onConnection(t.Context(), "c1"), ownedRequest(3, []string{"VRF/c"}, "c"))
	if err != nil || out.GetStatus().GetCode() == 0 || out.GetStatus().GetCode() == swerrors.CONFIRMATION_REQUIRED || !strings.Contains(out.GetStatus().GetMessage(), "a peer is up") {
		t.Fatalf("%+v %v", out, err)
	}
	if len(b.deletes) != 0 || len(b.ensured) != 0 {
		t.Fatalf("deleted %v, wrote %v", b.deletes, b.ensured)
	}
}
