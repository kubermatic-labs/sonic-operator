// SPDX-License-Identifier: Apache-2.0
package artifact

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// An agent of an earlier release said which certificate it loaded. Only the
// statement of the running process counts, and only for the declared files.
func TestLoadedTLSOfAnEarlierAgent(t *testing.T) {
	e, root := testEngine(t)
	pid := os.Getpid()
	stat, err := os.ReadFile("/proc/self/stat")
	if err != nil {
		t.Fatal(err)
	}
	_, rest, _ := strings.Cut(string(stat), ")")
	n := &Native{Engine: e, Run: func(context.Context, string, ...string) ([]byte, error) { return []byte(strconv.Itoa(pid)), nil }}
	cert, ca := Digest([]byte("certificate")), Digest([]byte("ca"))
	good := loadedTLS{MaterialID: strings.Repeat("0a", 16), Version: 1, PID: pid, BootID: n.BootID(), StartTicks: strings.Fields(rest)[19], Certificate: cert, ClientCA: ca}
	path := filepath.Join(root, loadedTLSPath)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	j := &journal{Files: []savedFile{{Slot: "AgentCertificate", Hash: cert}, {Slot: "AgentCA", Hash: ca}}}
	for name, tc := range map[string]struct {
		change func(*loadedTLS)
		ok     bool
	}{
		"loaded":            {func(*loadedTLS) {}, true},
		"other certificate": {func(p *loadedTLS) { p.Certificate = ca }, false},
		"other boot":        {func(p *loadedTLS) { p.BootID = "before" }, false},
		"other process":     {func(p *loadedTLS) { p.StartTicks = "1" }, false},
	} {
		t.Run(name, func(t *testing.T) {
			proof := good
			tc.change(&proof)
			data, _ := json.Marshal(proof)
			if err := os.WriteFile(path, data, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := n.verifyLoadedTLS(j); (err == nil) != tc.ok {
				t.Fatalf("%v, want accepted %v", err, tc.ok)
			}
		})
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if n.verifyLoadedTLS(j) == nil {
		t.Error("accepted without a statement")
	}
	if err := n.verifyLoadedTLS(&journal{Files: []savedFile{{Slot: "AgentBinary"}}}); err != nil {
		t.Errorf("a switchlet has no TLS files: %v", err)
	}
}
