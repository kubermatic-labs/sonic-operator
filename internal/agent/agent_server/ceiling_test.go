// SPDX-License-Identifier: Apache-2.0

package agent_server

import (
	"flag"
	"testing"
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
