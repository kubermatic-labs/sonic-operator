// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

// The parity tests compare the requests the switchlet derives from a compiled
// SwitchConfig with those push delivery sends for the same device objects.
// Push delivery's requests are recorded in testdata/push-requests, one file
// per fixture, so that the proof outlives push delivery.
// switchlet_parity_push_test.go shows that push delivery still sends exactly
// these; it is the only file here that needs push delivery, and holds the
// command that records them again.

// parityObject is a device object of a parity fixture, and the source of the
// entry in which the switchlet sends it (kind/target).
type parityObject struct {
	Kind, Source string
	Obj          client.Object
}

// pushRequest is one recorded request: the spec push delivery sends, whole and
// in its own order of lists, for the object behind Source. A System or
// Management request is recorded without owner, target and revision, which
// identify the object and not its configuration.
type pushRequest struct {
	Source string          `json:"source"`
	Spec   json.RawMessage `json:"spec"`
}

func pushRequestsPath(fixture string) string {
	return filepath.Join("testdata", "push-requests", fixture+".golden.json")
}

func encodePushRequests(t *testing.T, requests []pushRequest) []byte {
	t.Helper()
	out, err := json.MarshalIndent(requests, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	return append(out, '\n')
}

// recordedPushRequests reads the requests of a fixture, in the order push
// delivery sends them.
func recordedPushRequests(t *testing.T, fixture string) []pushRequest {
	t.Helper()
	raw, err := os.ReadFile(pushRequestsPath(fixture))
	if err != nil {
		t.Fatal(err)
	}
	var out []pushRequest
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for i, r := range out {
		if r.Source == "" || seen[r.Source] {
			t.Fatalf("%s: missing or duplicate source %q", fixture, r.Source)
		}
		seen[r.Source] = true
		compact := &bytes.Buffer{}
		if err := json.Compact(compact, r.Spec); err != nil {
			t.Fatal(err)
		}
		out[i].Spec = compact.Bytes()
	}
	return out
}
