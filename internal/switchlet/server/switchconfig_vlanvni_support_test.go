// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	swerrors "github.com/kubermatic-labs/sonic-operator/internal/switchlet/errors"
	pb "github.com/kubermatic-labs/sonic-operator/internal/switchlet/switchletpb"
	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
)

// txVLANVNIBackend is a transactional backend that handles VLANVNI entries
// together.
type txVLANVNIBackend struct {
	*txBackend
	runs []int
}

func (b *txVLANVNIBackend) NetworkVLANVNIs(ctx context.Context, requests []*swtypes.NetworkRequest, write bool) ([]*swtypes.NetworkResult, []*swtypes.Status) {
	results, statuses := make([]*swtypes.NetworkResult, len(requests)), make([]*swtypes.Status, len(requests))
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
		s.SwitchBackend = b
	}
	return s, b
}

// The switchlet reports vlanvni_batch_supported when it has the transaction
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
	out, err := (&proxyServer{SwitchBackend: &vlanVNIBatchBackend{}}).ApplySwitchConfig(t.Context(), request)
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
	if err != nil || first.GetStatus().GetCode() != swerrors.CONFIRMATION_REQUIRED {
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

// A manager that lost its memory while a batch awaits its confirmation sends
// the few entries an older switchlet gets. The switchlet attempts none of them, and
// its answer says that it takes batches, which is what the manager needs to
// confirm the batch: a confirm-only request with every entry of the
// generation, which may contain more than the batch, confirms it and writes
// nothing (#221; confirmUncut in internal/controller).
func TestSwitchConfigBusyAnswerLeadsToTheConfirmationOfABatch(t *testing.T) {
	t.Parallel()
	entry := func(i int) [2]string { return [2]string{"VLANVNI", fmt.Sprintf("n%d", i)} }
	var batch [][2]string
	for i := range 20 {
		batch = append(batch, entry(i))
	}
	for name, more := range map[string][][2]string{"same entries": nil, "one more entry": {entry(20)}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, b := vlanVNITxServer(t, true)
			if out, err := s.ApplySwitchConfig(onConnection(t.Context(), "c1"), switchConfigRequest(batch...)); err != nil || out.GetStatus().GetCode() != swerrors.CONFIRMATION_REQUIRED {
				t.Fatalf("%+v %v", out.GetStatus(), err)
			}
			out, err := s.ApplySwitchConfig(onConnection(t.Context(), "c2"), switchConfigRequest(batch[:8]...))
			if err != nil || out.GetStatus().GetCode() != swerrors.SERVER_ERROR || !out.GetVlanvniBatchSupported() || !out.GetConfirmOnlySupported() {
				t.Fatalf("busy answer %+v %v", out, err)
			}
			for _, r := range out.GetResults() {
				if r.GetAttempted() {
					t.Fatalf("%s attempted while another transaction is in flight", r.GetSource())
				}
			}
			all := switchConfigRequest(append(slices.Clone(batch), more...)...)
			all.ConfirmOnly = true
			out, err = s.ApplySwitchConfig(onConnection(t.Context(), "c2"), all)
			want := uint32(0)
			if more != nil {
				want = swerrors.NOT_IN_FLIGHT
			}
			if err != nil || out.GetStatus().GetCode() != want {
				t.Fatalf("confirmation %+v %v", out.GetStatus(), err)
			}
			for i, r := range out.GetResults() {
				if r.GetAttempted() != (i < len(batch)) || i < len(batch) && r.GetStatus().GetCode() != 0 {
					t.Fatalf("%s: %+v", r.GetSource(), r)
				}
			}
			if !slices.Equal(b.runs, []int{20}) {
				t.Fatalf("written runs %v, want the batch only", b.runs)
			}
		})
	}
}
