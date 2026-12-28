// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"encoding/json"
	"testing"
)

func TestTraditionalBGPDefaultRetainsLegacyWire(t *testing.T) {
	for _, tc := range []struct{ name, mode string }{{"omitted mode", ""}, {"explicit default", `"mode":"Unified",`}} {
		t.Run(tc.name, func(t *testing.T) {
			obj := networkTestObject(t, "BGP", `{`+tc.mode+`"localASN":65001,"routerID":"192.0.2.1"}`)
			r, _, err := networkDesired("BGP", obj)
			if err != nil {
				t.Fatal(err)
			}
			var wire map[string]json.RawMessage
			_ = json.Unmarshal(r.Spec, &wire)
			if _, exists := wire["mode"]; exists {
				t.Fatal("default backend broke strict legacy switchlet decoding")
			}
		})
	}
}
