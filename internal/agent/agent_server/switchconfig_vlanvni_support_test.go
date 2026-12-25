// SPDX-License-Identifier: Apache-2.0

package agent_server

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	agenterrors "github.com/kubermatic-labs/sonic-operator/internal/agent/errors"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
	pb "github.com/kubermatic-labs/sonic-operator/pkg/agent/proto"
)

// txVLANVNIBackend is a transactional backend that handles VLANVNI entries
// together.
type txVLANVNIBackend struct {
	*txBackend
	runs []int
}

func (b *txVLANVNIBackend) NetworkVLANVNIs(ctx context.Context, requests []*agent.NetworkRequest, write bool) ([]*agent.NetworkResult, []*agent.Status) {
	results, statuses := make([]*agent.NetworkResult, len(requests)), make([]*agent.Status, len(requests))
	if write {
		b.runs = append(b.runs, len(requests))
	}
	for i, r := range requests {
		if write {
			results[i], statuses[i] = b.EnsureNetworkResource(ctx, r)
		} else {
			results[i], statuses[i] = b.GetNetworkResource(ctx, r)
		}
	}
	return results, statuses
}

func vlanVNITxServer(t *testing.T, batching bool) (*proxyServer, *txVLANVNIBackend) {
	t.Helper()
	b := &txVLANVNIBackend{txBackend: &txBackend{applied: map[string]bool{}, saved: map[string]bool{}}}
	dir := filepath.Join(t.TempDir(), "txn")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	s := txServerAt(t, dir, b.txBackend, &txClock{sec: 10})
	if batching {
		s.SwitchAgent = b
	}
	return s, b
}

// The agent reports vlanvni_batch_supported when it has the transaction
// engine and its backend handles VLANVNI entries together, in every answer
// to a generation (#221).
func TestSwitchConfigReportsVLANVNIBatchSupport(t *testing.T) {
	t.Parallel()
	request := switchConfigRequest([2]string{"VLANVNI", "n1"}, [2]string{"VLANVNI", "n2"})
	for _, batching := range []bool{true, false} {
		s, b := vlanVNITxServer(t, batching)
		for _, conn := range []string{"c1", "c2"} { // applied, then confirmed
			out, err := s.ApplySwitchConfig(onConnection(t.Context(), conn), request)
			if err != nil || !out.GetTransactional() || out.GetVlanvniBatchSupported() != batching {
				t.Fatalf("batching=%v %s: supported=%v transactional=%v %v", batching, conn, out.GetVlanvniBatchSupported(), out.GetTransactional(), err)
			}
		}
		if batching && (len(b.runs) != 1 || b.runs[0] != 2) {
			t.Fatalf("runs %v", b.runs)
		}
	}
	// Without the engine entries are written one at a time.
	out, err := (&proxyServer{SwitchAgent: &vlanVNIBatchBackend{}}).ApplySwitchConfig(t.Context(), request)
	if err != nil || out.GetVlanvniBatchSupported() || out.GetTransactional() {
		t.Fatalf("without the engine: %+v %v", out, err)
	}
}

// An older manager does not know the field: it sends up to 8 EVPN entries
// and confirms them as before, and ignores the field in the answer, whose
// number no earlier release used.
func TestSwitchConfigVLANVNIBatchWithAnOlderManager(t *testing.T) {
	t.Parallel()
	s, b := vlanVNITxServer(t, true)
	var entries [][2]string
	for _, id := range []string{"1", "2", "3", "4", "5", "6", "7", "8"} {
		entries = append(entries, [2]string{"VLANVNI", "n" + id})
	}
	request := switchConfigRequest(entries...)
	first, err := s.ApplySwitchConfig(onConnection(t.Context(), "c1"), request)
	if err != nil || first.GetStatus().GetCode() != agenterrors.CONFIRMATION_REQUIRED {
		t.Fatalf("%+v %v", first.GetStatus(), err)
	}
	out, err := s.ApplySwitchConfig(onConnection(t.Context(), "c2"), request)
	if err != nil || out.GetStatus().GetCode() != 0 || len(out.GetResults()) != 8 || len(b.runs) != 1 {
		t.Fatalf("%+v runs %v %v", out.GetStatus(), b.runs, err)
	}
	field := (&pb.ApplySwitchConfigResponse{}).ProtoReflect().Descriptor().Fields().ByName("vlanvni_batch_supported")
	if field == nil || field.Number() != 9 {
		t.Fatalf("field %v", field)
	}
}
