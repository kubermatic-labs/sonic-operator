// SPDX-License-Identifier: Apache-2.0
package sonic

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/artifactstate"
)

// While an artifact operation holds the reservation, for example a switchlet
// upgrade that awaits its proof, no transaction gets its snapshot. The refusal
// comes before CONFIG_DB is read, so this needs no Redis.
func TestTransactionDoesNotStartDuringAnArtifactOperation(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	m := &SonicBackend{networkJournalDir: t.TempDir(), artifactStateDir: dir}
	if err := os.Chmod(m.networkJournalDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(m.networkJournalDir, ".lock"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	store := func(phase string) {
		if err := artifactstate.Store(dir, artifactstate.Reservation{Version: 1, Owner: "u", Token: strings.Repeat("a", 32), Manifest: strings.Repeat("b", 64), Phase: phase}); err != nil {
			t.Fatal(err)
		}
	}
	g := &networkGroup{m: m}
	store("Active")
	if _, err := g.Snapshot(t.Context()); !errors.Is(err, artifactstate.ErrReserved) {
		t.Fatalf("transaction started during an artifact operation: %v", err)
	}
	store("Idle")
	if err := g.checkOtherWriters(t.Context(), hostWriterLocks{}); err != nil {
		t.Fatalf("a finished artifact operation still blocks: %v", err)
	}
}
