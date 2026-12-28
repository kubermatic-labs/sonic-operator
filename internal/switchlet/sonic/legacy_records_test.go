// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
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

// legacyRecordDir returns a journal directory of an earlier release that holds the
// record testdata/legacy_records/<fixture> as file. The records were written by
// the last release that wrote them.
func legacyRecordDir(t *testing.T, file, fixture string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join("testdata", "legacy_records", fixture))
	if err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string][]byte{".lock": nil, file: data} {
		if err := os.WriteFile(filepath.Join(dir, name), content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestLegacyRecords(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing")
	for _, tc := range []struct {
		name           string
		vlan, breakout string
		unfinished     string
	}{
		{name: "not configured"},
		{name: "missing directories", vlan: missing, breakout: missing + "-breakout"},
		{name: "finished", vlan: legacyRecordDir(t, "vlan-100.json", "vlan-finished.json"), breakout: legacyRecordDir(t, legacyBreakoutFile, "breakout-finished.json")},
		{name: "temporary file", vlan: legacyRecordDir(t, ".vlan-100.json.tmp", "vlan-unfinished.json")},
		{name: "unfinished VLAN", vlan: legacyRecordDir(t, "vlan-100.json", "vlan-unfinished.json"), unfinished: "vlan-100.json"},
		{name: "unfinished breakout", breakout: legacyRecordDir(t, legacyBreakoutFile, "breakout-unfinished.json"), unfinished: legacyBreakoutFile},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := &SonicBackend{}
			if err := m.ConfigureLegacyRecords(tc.vlan, tc.breakout); err != nil {
				t.Fatal(err)
			}
			err := m.checkLegacyRecords()
			if tc.unfinished == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if !errors.Is(err, artifactstate.ErrForeignPending) || !strings.Contains(err.Error(), tc.unfinished) || !strings.Contains(err.Error(), "Install the switch again") {
				t.Fatalf("unfinished record: %v", err)
			}
		})
	}
	if _, err := os.Stat(missing); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("a missing directory was created")
	}
}

func TestLegacyRecordOfOneVLAN(t *testing.T) {
	m := &SonicBackend{legacyVLANDir: legacyRecordDir(t, "vlan-100.json", "vlan-finished.json")}
	if err := m.checkLegacyVLAN(100); !errors.Is(err, errLegacyVLAN) || !strings.Contains(err.Error(), "vlan-100.json") {
		t.Fatalf("recorded VLAN: %v", err)
	}
	if err := m.checkLegacyVLAN(10); err != nil {
		t.Fatalf("another VLAN: %v", err)
	}
}

// A record that cannot be trusted refuses every write, and not as an
// unfinished one, which the recovery of the switchlet binary may pass.
func TestLegacyRecordsUnsafe(t *testing.T) {
	replace := func(from, to string) func(t *testing.T, dir, path string) {
		return func(t *testing.T, _, path string) {
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			changed := strings.Replace(string(data), from, to, 1)
			if changed == string(data) {
				t.Fatalf("%q is not in the record", from)
			}
			if err := os.WriteFile(path, []byte(changed), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	rename := func(name string) func(t *testing.T, dir, path string) {
		return func(t *testing.T, dir, path string) {
			if err := os.Rename(path, filepath.Join(dir, name)); err != nil {
				t.Fatal(err)
			}
		}
	}
	for name, damage := range map[string]func(t *testing.T, dir, path string){
		"symlink": func(t *testing.T, _, path string) {
			if err := os.Rename(path, path+".original"); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(path+".original", path); err != nil {
				t.Fatal(err)
			}
		},
		"hard link": func(t *testing.T, _, path string) {
			if err := os.Link(path, path+".link"); err != nil {
				t.Fatal(err)
			}
		},
		"public record": func(t *testing.T, _, path string) {
			if err := os.Chmod(path, 0o644); err != nil {
				t.Fatal(err)
			}
		},
		"public directory": func(t *testing.T, dir, _ string) {
			if err := os.Chmod(dir, 0o755); err != nil {
				t.Fatal(err)
			}
		},
		"truncated": func(t *testing.T, _, path string) {
			if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"tampered owner":   replace(`"owner_id":"vlan-owner"`, `"owner_id":"attacker"`),
		"no checksum":      replace(`"checksum":`, `"check":`),
		"unknown record":   rename("other.json"),
		"noncanonical ID":  rename("vlan-0100.json"),
		"out of range ID":  rename("vlan-4095.json"),
		"breakout as VLAN": rename(legacyBreakoutFile),
	} {
		t.Run(name, func(t *testing.T) {
			dir := legacyRecordDir(t, "vlan-100.json", "vlan-finished.json")
			damage(t, dir, filepath.Join(dir, "vlan-100.json"))
			m := &SonicBackend{legacyVLANDir: dir}
			if err := m.checkLegacyRecords(); err == nil || errors.Is(err, artifactstate.ErrForeignPending) {
				t.Fatalf("unsafe record: %v", err)
			}
		})
	}
}

func TestConfigureLegacyRecords(t *testing.T) {
	for _, tc := range []struct{ name, vlan, breakout string }{
		{"relative VLAN directory", "vlan", ""},
		{"relative breakout directory", "", "breakout"},
		{"shared directory", "/journal", "/journal/"},
		{"network journal", "/network", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := &SonicBackend{networkJournalDir: "/network"}
			if err := m.ConfigureLegacyRecords(tc.vlan, tc.breakout); err == nil || m.legacyVLANDir != "" || m.legacyBreakoutDir != "" {
				t.Fatalf("accepted: %v", err)
			}
		})
	}
}

// The supervisor may restore its previous switchlet binary next to an unfinished
// record of an earlier release, but not next to one it cannot read. Any other
// artifact operation waits in both cases.
func TestArtifactFenceChecksLegacyRecords(t *testing.T) {
	const token, manifest = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	for _, damaged := range []bool{false, true} {
		vlans := legacyRecordDir(t, "vlan-100.json", "vlan-unfinished.json")
		if damaged {
			if err := os.WriteFile(filepath.Join(vlans, "vlan-100.json"), []byte("{"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		network, state := t.TempDir(), t.TempDir()
		for _, dir := range []string{network, state} {
			if err := os.Chmod(dir, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(network, ".lock"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		f := &ArtifactWriterFence{backend: &SonicBackend{legacyVLANDir: vlans, networkJournalDir: network, artifactStateDir: state}}
		called := false
		action := func() error { called = true; return nil }
		if err := f.WithMutation(t.Context(), action); err == nil || called {
			t.Fatalf("damaged=%v: mutation ran: %v", damaged, err)
		}
		if err := artifactstate.Store(state, artifactstate.Reservation{Version: 1, Owner: "artifact", Token: token, Manifest: manifest, Phase: "Active"}); err != nil {
			t.Fatal(err)
		}
		err := f.WithSwitchletRecovery(t.Context(), "artifact", token, manifest, action)
		if (err == nil) == damaged || called == damaged {
			t.Fatalf("damaged=%v: recovery of the switchlet: called=%v %v", damaged, called, err)
		}
	}
}
