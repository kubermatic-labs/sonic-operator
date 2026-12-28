// SPDX-License-Identifier: Apache-2.0

package agent_server

import (
	"errors"
	"flag"
	"testing"

	pb "github.com/kubermatic-labs/sonic-operator/internal/agent/agentpb"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/ceiling"
)

// parseWriteFlags parses args into the agent's write flags and restores
// their values when the test ends.
func parseWriteFlags(t *testing.T, args ...string) *flag.FlagSet {
	t.Helper()
	bools := map[string]*bool{
		"read-only": readOnly, "allow-authoritative-vlans": allowAuthoritativeVLANs, "allow-breakout": allowBreakout,
		"allow-network-config": allowNetworkConfig, "allow-frr-migration": allowFRRMigration, "allow-traffic-policy": allowTrafficPolicy,
		"allow-redundancy": allowRedundancy, "allow-host-config": allowHostConfig, "allow-artifacts": allowArtifacts,
	}
	saved := map[string]bool{}
	fs := flag.NewFlagSet("agent", flag.ContinueOnError)
	for name, p := range bools {
		saved[name] = *p
		def := name == "read-only"
		*p = def
		fs.BoolVar(p, name, def, "")
	}
	savedCeiling := *writeCeiling
	*writeCeiling = ""
	fs.StringVar(writeCeiling, "write-ceiling", "", "")
	t.Cleanup(func() {
		for name, p := range bools {
			*p = saved[name]
		}
		*writeCeiling = savedCeiling
	})
	if err := fs.Parse(args); err != nil {
		t.Fatal(err)
	}
	return fs
}

func TestWriteCeilingFlag(t *testing.T) {
	f := flag.Lookup("write-ceiling")
	if f == nil || f.DefValue != "" {
		t.Fatalf("--write-ceiling must exist and default to unset (the deprecated flags' observe-only default): %+v", f)
	}
	for _, tt := range []struct {
		name string
		args []string
		want string
	}{
		{"defaults are observe-only", nil, "observe-only"},
		{"deprecated flags keep working", []string{"--read-only=false", "--allow-network-config", "--allow-traffic-policy"}, "base,network,traffic-policy"},
		{"deprecated read-only without groups", []string{"--read-only=false"}, "base"},
		{"deprecated group flags without read-only=false", []string{"--allow-network-config", "--allow-breakout"}, "observe-only"},
		{"ceiling alone", []string{"--write-ceiling=network,redundancy"}, "network,redundancy"},
		{"ceiling cannot widen deprecated flags", []string{"--write-ceiling=base,network,traffic-policy,breakout,host", "--read-only=false", "--allow-network-config"}, "base,network"},
		{"ceiling cannot widen read-only", []string{"--write-ceiling=network", "--read-only=true"}, "observe-only"},
		{"ceiling narrows deprecated flags", []string{"--write-ceiling=observe-only", "--read-only=false", "--allow-network-config"}, "observe-only"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fs := parseWriteFlags(t, tt.args...)
			c, err := resolveWriteCeiling(fs)
			if err != nil || c.String() != tt.want {
				t.Fatalf("ceiling = %q, %v; want %q", c, err, tt.want)
			}
		})
	}
	fs := parseWriteFlags(t, "--write-ceiling=network,typo")
	if _, err := resolveWriteCeiling(fs); err == nil {
		t.Fatal("an invalid ceiling was accepted")
	}
}

// A generation is admitted only when the ceiling allows every entry of it.
func TestAdmitSwitchConfigChecksEveryEntry(t *testing.T) {
	t.Parallel()
	const all = "base,network,traffic-policy,redundancy,frr-migration,host"
	for _, tc := range []struct {
		name, ceiling string
		kinds         []string
		code          CallCode
	}{
		{"all groups", all, []string{"VRF", "ACLPolicy", "VLANVNI", "VLAN", "System"}, 0},
		{"network only", "network", []string{"VRF", "BGPPeer"}, 0},
		{"observe-only", "observe-only", []string{"VRF"}, CodePermissionDenied},
		{"without network", "base,breakout", []string{"VRF"}, CodePermissionDenied},
		{"ACL without traffic-policy", "network,redundancy", []string{"VRF", "ACLPolicy"}, CodePermissionDenied},
		{"VNI without redundancy", "network,traffic-policy", []string{"VRF", "VLANVNI"}, CodePermissionDenied},
		{"VLAN without base", "network", []string{"VRF", "VLAN"}, CodePermissionDenied},
		{"host without host", "base,network", []string{"VRF", "System"}, CodePermissionDenied},
		{"FRR migration without its group", "network,traffic-policy,redundancy", []string{"FRRMigration"}, CodePermissionDenied},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, err := ceiling.Parse(tc.ceiling)
			if err != nil {
				t.Fatal(err)
			}
			request := &pb.ApplySwitchConfigRequest{SwitchConfigUid: "sc", Generation: 1}
			for i, kind := range tc.kinds {
				request.Entries = append(request.Entries, &pb.SwitchConfigEntry{Source: kind + "/x", Network: &pb.NetworkRequest{Kind: kind, OwnerId: string(rune('a' + i))}})
			}
			err = AdmitSwitchConfig(c, request)
			var refused *CallError
			if errors.As(err, &refused) != (tc.code != 0) || (refused != nil && refused.Code != tc.code) || (tc.code == 0 && err != nil) {
				t.Fatalf("%v, want code %v", err, tc.code)
			}
		})
	}
}

// Without a flag the agent writes nothing and keeps no journal.
func TestSafeFlagDefaults(t *testing.T) {
	t.Parallel()
	for name, want := range map[string]string{
		"read-only": "true", "allow-network-config": "false", "allow-host-config": "false", "allow-breakout": "false",
		"allow-authoritative-vlans": "false", "allow-artifacts": "false", "switchlet": "false",
		"vlan-authority-journal-dir": "", "network-journal-dir": "", "breakout-journal-dir": "", "host-journal-dir": "",
	} {
		if f := flag.Lookup(name); f == nil || f.DefValue != want {
			t.Errorf("--%s: %+v, want default %q", name, f, want)
		}
	}
}

func TestRemovedFlagsAreGone(t *testing.T) {
	t.Parallel()
	for name := range removedFlags {
		if flag.Lookup(name) != nil {
			t.Errorf("--%s is both a flag and a removed flag", name)
		}
	}
}
