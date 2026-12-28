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
// SwitchConfig with the requests recorded for the same device objects in
// testdata/recorded-requests, one file per fixture. Nothing records them
// again: a change of a request that is meant to differ is edited by hand.

// parityObject is a device object of a parity fixture, and the source of the
// entry in which the switchlet sends it (kind/target).
type parityObject struct {
	Kind, Source string
	Obj          client.Object
}

// recordedRequest is one recorded request: the whole spec, in its own
// order of lists, for the object behind Source. A System or
// Management request is recorded without owner, target and revision, which
// identify the object and not its configuration.
type recordedRequest struct {
	Source string          `json:"source"`
	Spec   json.RawMessage `json:"spec"`
}

func recordedRequestsPath(fixture string) string {
	return filepath.Join("testdata", "recorded-requests", fixture+".golden.json")
}

// recordedRequests reads the requests of a fixture, in their recorded order.
func recordedRequests(t *testing.T, fixture string) []recordedRequest {
	t.Helper()
	raw, err := os.ReadFile(recordedRequestsPath(fixture))
	if err != nil {
		t.Fatal(err)
	}
	var out []recordedRequest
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
