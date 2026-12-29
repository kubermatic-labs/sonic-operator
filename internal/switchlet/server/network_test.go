// SPDX-License-Identifier: Apache-2.0

package server

import (
	"encoding/json"
	"flag"
	"strings"
	"testing"

	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
)

func TestGroupedNetworkEnvelope(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"BufferPool", "BufferProfile", "BufferPG", "BufferQueue", "ACLPolicy", "ACLBinding", "QoSMap", "Scheduler", "QoSBinding", "MLAG", "VXLANTunnel", "VLANVNI", "EVPNPeer"} {
		t.Run(kind, func(t *testing.T) {
			for _, tc := range []struct {
				name, kind string
				valid      bool
			}{
				{"canonical", kind, true},
				{"lowercase", strings.ToLower(kind), false},
				{"space", kind + " ", false},
				{"null", kind + "\x00", false},
			} {
				t.Run(tc.name, func(t *testing.T) {
					for _, write := range []bool{false, true} {
						err := swtypes.ValidateNetworkRequest(&swtypes.NetworkRequest{Kind: tc.kind, OwnerID: "uid", Spec: json.RawMessage(`{}`)}, write)
						if (err == nil) != tc.valid {
							t.Fatalf("write=%v err=%v", write, err)
						}
					}
				})
			}
		})
	}
}

func TestTrafficPolicyFlagDefaultsDisabled(t *testing.T) {
	t.Parallel()
	f := flag.Lookup("allow-traffic-policy")
	if f == nil || f.DefValue != "false" {
		t.Fatalf("traffic policy must have an independent, default-disabled flag: %v", f)
	}
}

func TestRedundancyFlagDefaultsDisabled(t *testing.T) {
	t.Parallel()
	f := flag.Lookup("allow-redundancy")
	if f == nil || f.DefValue != "false" {
		t.Fatalf("redundancy must have an independent, default-disabled flag: %v", f)
	}
}

func TestFRRMigrationEnvelope(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, kind string
		valid      bool
	}{
		{"canonical", "FRRMigration", true},
		{"lowercase", "frrmigration", false},
		{"mixed case", "FrrMigration", false},
		{"uppercase", "FRRMIGRATION", false},
		{"space suffix", "FRRMigration ", false},
		{"null suffix", "FRRMigration\x00", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, write := range []bool{false, true} {
				r := &swtypes.NetworkRequest{Kind: tc.kind, OwnerID: "uid", Spec: json.RawMessage(`{"mode":"Unified"}`)}
				if err := swtypes.ValidateNetworkRequest(r, write); (err == nil) != tc.valid {
					t.Fatalf("kind=%q write=%v err=%v", tc.kind, write, err)
				}
			}
		})
	}
}

func TestFRRMigrationFlagDefaultsDisabled(t *testing.T) {
	t.Parallel()
	f := flag.Lookup("allow-frr-migration")
	if f == nil || f.DefValue != "false" {
		t.Fatalf("migration must have an independent, default-disabled flag: %v", f)
	}
}

type networkJournalBackend struct{ calls int }

func (b *networkJournalBackend) ConfigureNetworkJournal(string) error { b.calls++; return nil }
func TestNetworkJournalStartupOnly(t *testing.T) {
	b := &networkJournalBackend{}
	if err := configureNetworkJournal(b, "", true, false); err == nil {
		t.Fatal("missing journal accepted")
	}
	if err := configureNetworkJournal(b, "", true, true); err != nil {
		t.Fatal(err)
	}
	if err := configureNetworkJournal(b, "relative", false, true); err == nil {
		t.Fatal("relative path accepted")
	}
	if err := configureNetworkJournal(b, "/private/network", false, true); err != nil || b.calls != 1 {
		t.Fatalf("configured disabled writer: %v calls=%d", err, b.calls)
	}
}
