// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"strings"
	"testing"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/ceiling"
	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
)

type mlagBackend struct {
	*ownBackend
	calls int
}

func (b *mlagBackend) CheckMLAG(context.Context, *swtypes.NetworkRequest) (string, string, error) {
	b.calls++
	return api.SwitchConfigMLAGReasonEligible, "ok", nil
}

// A section the write ceiling would refuse is not eligible: released, it
// would fail the generation.
func TestSwitchletMLAGCheckHonoursTheWriteCeiling(t *testing.T) {
	s, own, _, _ := ownServer(t)
	b := &mlagBackend{ownBackend: own}
	s.SwitchBackend = b
	var checker switchlet.MLAGChecker = newSwitchletApplier(s, s.writes)
	r := &swtypes.NetworkRequest{Kind: "MLAG", OwnerID: "o"}

	writes := func(groups string) ceiling.Ceiling {
		c, err := ceiling.Parse(groups)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	s.writes = writes("base,network")
	got, err := checker.CheckMLAG(t.Context(), r)
	if err != nil || got.Reason != api.SwitchConfigMLAGReasonWriteCeiling || !strings.Contains(got.Message, "redundancy") || b.calls != 0 {
		t.Fatalf("%+v %v, %d calls", got, err, b.calls)
	}
	s.writes = writes("base,network,redundancy")
	if got, err := checker.CheckMLAG(t.Context(), r); err != nil || got.Reason != api.SwitchConfigMLAGReasonEligible || b.calls != 1 {
		t.Fatalf("%+v %v, %d calls", got, err, b.calls)
	}
	s.SwitchBackend = own
	if _, err := checker.CheckMLAG(t.Context(), r); err == nil {
		t.Fatal("a backend without the check cannot say eligible")
	}
}
