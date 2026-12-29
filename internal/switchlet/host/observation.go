// SPDX-License-Identifier: Apache-2.0
package host

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"

	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/artifactstate"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn"
)

// errObserveLocked keeps an observation under the host record lock.
var errObserveLocked = errors.New("host observation needs the host record lock")

// recordMark is the host record at one moment, together with what identifies
// a later change of it or of the host state it describes.
type recordMark struct {
	record *record
	// valid: the identity below was read. info is nil without a host.json.
	valid bool
	info  os.FileInfo
	// file keeps the inode of info, so that a later record cannot reuse it.
	file func()
	// free: an observation may run without the record lock, if fence and the
	// record are the same afterwards.
	free  bool
	fence string
}

func (m *recordMark) close() {
	if m.file != nil {
		m.file()
		m.file = nil
	}
}

// markRecord marks r, the record read under the record lock that the caller
// holds. An observation stays under the lock while a management transaction is
// pending, since it can issue a challenge, inside a SwitchConfig transaction,
// since it decides on the confirmation, and when the backend asks for it.
func (e *Engine) markRecord(ctx context.Context, q Request, r *record) recordMark {
	m := recordMark{record: r}
	root, err := openStore(e.dir)
	if err != nil {
		return m
	}
	defer func() { _ = root.Close() }()
	_, info, release, err := readRecordSnapshot(root)
	if err != nil {
		return m
	}
	m.valid, m.info, m.file = true, info, release
	if r.Pending != nil || txn.IsWithin(ctx) {
		return m
	}
	fence, err := e.backend.ObservationFence(ctx, q)
	m.fence, m.free = fence, err == nil
	return m
}

// unchanged reports whether r, read under the record lock that the caller
// holds, is the marked record in the same file, and, for an observation that
// ran without the lock, that the backend's fence is the same as well. Every
// save of the record renames a new file, so one that left equal content is a
// change too.
func (e *Engine) unchanged(ctx context.Context, q Request, r *record, before recordMark) bool {
	now := e.markRecord(ctx, q, r)
	defer now.close()
	if !before.valid || !now.valid || !reflect.DeepEqual(before.record, now.record) {
		return false
	}
	if (before.info != nil || now.info != nil) && !sameRecordIdentity(before.info, now.info) {
		return false
	}
	return !before.free || (now.free && before.fence == now.fence)
}

// ObservationFence covers the holders of the host record lock that change host
// state and may leave the record as it is:
//
//   - the restore of a SwitchConfig transaction, by the switchlet or by the
//     rollback watchdog, also when it fails halfway. It needs an entry in the
//     transaction journal, which is replaced when the entry is made;
//   - an artifact publication, which makes a reservation first;
//   - the host bootstrap, which writes its receipt first;
//   - the imported boot MAC adapter, which leaves no trace. Management
//     observations of a switch with such an adapter stay under the lock.
//
// It relies on nothing these holders do not do already: the watchdog and the
// supervisor on the switch can be older than the switchlet.
func (n *Native) ObservationFence(ctx context.Context, q Request) (string, error) {
	if n.ReservationIdentity == nil {
		return "", errObserveLocked
	}
	if q.Kind == "Management" {
		var p NativeProfile
		b, err := n.read(profileFile)
		if err != nil || strictDecodeLimit(b, &p, 256<<10) != nil || len(p.LegacyMACHooks) > 0 {
			return "", errObserveLocked
		}
	}
	reservation, err := n.ReservationIdentity(ctx)
	if err != nil {
		return "", err
	}
	receipt, err := artifactstate.FileIdentity(RecoveryReceiptFile)
	if err != nil {
		return "", err
	}
	transaction := ""
	if n.transactionDir != "" {
		// Before InFlight: an entry made in between must not lend its
		// identity to the journal that held none.
		if transaction, err = artifactstate.FileIdentity(filepath.Join(n.transactionDir, txn.JournalFile)); err != nil {
			return "", err
		}
		if entry, err := txn.InFlight(n.transactionDir); err != nil || entry != nil {
			return "", errObserveLocked
		}
	}
	fence, err := json.Marshal([]string{reservation, receipt, transaction})
	return string(fence), err
}
