// SPDX-License-Identifier: Apache-2.0
package artifact

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func testEngine(t *testing.T) (*Engine, string) {
	t.Helper()
	root := t.TempDir()
	for _, p := range []string{"usr/local/sbin", "etc/sonic-operator-switchlet", "etc/systemd/system", "host/artifacts"} {
		if err := os.MkdirAll(filepath.Join(root, p), 0700); err != nil {
			t.Fatal(err)
		}
	}
	e, err := Open(root, "/host/artifacts", Policy{Baseline: SwitchletBaseline}, func() error { return nil }, func() error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.Close() })
	return e, root
}

// testELF is a structurally valid ELF header; nothing executes it.
func testELF() []byte {
	elf := make([]byte, 120)
	copy(elf, []byte{'\x7f', 'E', 'L', 'F', 2, 1, 1})
	binary.LittleEndian.PutUint16(elf[16:], 2)
	binary.LittleEndian.PutUint16(elf[18:], 62)
	binary.LittleEndian.PutUint32(elf[20:], 1)
	binary.LittleEndian.PutUint64(elf[32:], 64)
	binary.LittleEndian.PutUint16(elf[52:], 64)
	binary.LittleEndian.PutUint16(elf[54:], 56)
	binary.LittleEndian.PutUint16(elf[56:], 1)
	binary.LittleEndian.PutUint32(elf[64:], 1)
	return elf
}

func TestSymlinkDestinationIsRefused(t *testing.T) {
	f := newFakeSwitch(t)
	p := filepath.Join(f.root, switchletBinaryPath)
	if err := os.Rename(p, p+".real"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(p+".real", p); err != nil {
		t.Fatal(err)
	}
	if _, err := f.e.Ensure(f.b, time.Now()); err == nil {
		t.Fatal("accepted symlink destination")
	}
}

func TestCandidateMustBeAnExecutable(t *testing.T) {
	f := newFakeSwitch(t)
	data := []byte("\x7fELFnot-an-executable " + SwitchletProofProtocol)
	f.b.Files = []File{{Slot: slotBinary, Data: data, SHA256: Digest(data)}}
	if _, err := f.e.Ensure(f.b, time.Now()); err == nil || !strings.Contains(err.Error(), "ELF") {
		t.Fatalf("truncated candidate: %v", err)
	}
}

func TestJournalHoldsNoContent(t *testing.T) {
	f := newFakeSwitch(t)
	f.stage()
	raw, err := os.ReadFile(filepath.Join(f.root, "host/artifacts/journal.json"))
	if err != nil || bytes.Contains(raw, []byte(SwitchletProofProtocol)) || bytes.Contains(raw, []byte(`"data"`)) {
		t.Fatalf("%v %s", err, raw)
	}
}

// A file that changed after staging belongs to whoever changed it.
func TestStagingConflictPreservesLocalEdit(t *testing.T) {
	for _, expired := range []bool{false, true} {
		f := newFakeSwitch(t)
		f.stage()
		f.write(switchletBinaryPath, []byte("local-change"), 0755)
		if expired {
			f.uptime += 6 * time.Minute
		}
		if err := f.e.Tick(time.Now()); (err == nil) != expired {
			t.Fatalf("expired=%v: %v", expired, err)
		}
		if string(f.installed()) != "local-change" || f.restarts != 0 {
			t.Fatalf("expired=%v: overwrote a local edit", expired)
		}
	}
}

func TestCorruptActiveManifestCannotEscapeAllowlist(t *testing.T) {
	f := newFakeSwitch(t)
	f.confirm()
	j := f.journal()
	j.Active.Files[0].Path = "etc/passwd"
	if err := f.e.save(j); err != nil {
		t.Fatal(err)
	}
	if _, err := f.e.load(); err == nil {
		t.Fatal("accepted corrupt active recovery destination")
	}
}

// A rollback restores the last confirmed version, also when the installed file
// drifted, and keeps it for the next boot.
func TestRollbackRestoresLastConfirmedVersion(t *testing.T) {
	f := newFakeSwitch(t)
	f.confirm()
	confirmed := f.installed()
	first := f.journal().Token
	f.write(switchletBinaryPath, append(bytes.Clone(confirmed), []byte("drift")...), 0755)
	f.next("v3")
	f.stage()
	if _, err := os.Stat(filepath.Join(f.root, "host/artifacts", first)); err != nil {
		t.Fatal("confirmed content removed before the next confirmation")
	}
	f.tick(2)
	f.timeout()
	if !bytes.Equal(f.installed(), confirmed) || f.journal().Phase != "RolledBack" {
		t.Fatal("rollback restored drift instead of the last confirmed version")
	}
	if err := os.Remove(filepath.Join(f.root, switchletBinaryPath)); err != nil {
		t.Fatal(err)
	}
	f.reboot()
	if err := f.e.RestoreBoot(); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(f.installed(), confirmed) {
		t.Fatal("a failed update discarded the confirmed version")
	}
}

func TestConfirmedUpdatePrunesUnreferencedPrivateContent(t *testing.T) {
	f := newFakeSwitch(t)
	f.confirm()
	first := f.journal().Token
	f.next("v3")
	f.confirm()
	if _, err := os.Stat(filepath.Join(f.root, "host/artifacts", first)); !os.IsNotExist(err) {
		t.Fatal("unreferenced prior content accumulated")
	}
}

func TestWallClockStepCannotExtendRecovery(t *testing.T) {
	f := newFakeSwitch(t)
	f.stage()
	f.tick(2)
	f.uptime += 6 * time.Minute
	if err := f.e.Tick(time.Now().Add(-24 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	f.wantOld()
}

func TestInstallModesIgnoreSupervisorUmask(t *testing.T) {
	previous := syscall.Umask(0077)
	defer syscall.Umask(previous)
	f := newFakeSwitch(t)
	f.stage()
	f.tick(1)
	if info, err := os.Stat(filepath.Join(f.root, switchletBinaryPath)); err != nil || info.Mode().Perm() != 0755 {
		t.Fatalf("wrong installed mode: %v %v", info, err)
	}
}
