// SPDX-License-Identifier: Apache-2.0

package switchlet

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
)

func TestTranslateBreakouts(t *testing.T) {
	sc := vlanSwitchConfig()
	sc.Spec.Breakouts = []api.SwitchConfigBreakout{{Port: "Ethernet0", Mode: "4x25G[10G]", ChildAdminState: api.AdminStateDown}, {Port: "Ethernet4", Mode: "1x100G", ChildAdminState: api.AdminStateUp}}
	d, err := Translate(sc, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	// They come first: the ports of the other entries can be theirs.
	for i, want := range []string{`{"port":"Ethernet0","mode":"4x25G[10G]","childAdminState":"down"}`, `{"port":"Ethernet4","mode":"1x100G","childAdminState":"up"}`} {
		e := d.Entries[i]
		if e.Network.Kind != swtypes.KindBreakout || e.Source != "Breakout/"+sc.Spec.Breakouts[i].Port || !bytes.Equal(e.Network.Spec, json.RawMessage(want)) {
			t.Errorf("entry %d: %s %s %s", i, e.Source, e.Network.Kind, e.Network.Spec)
		}
	}
	// A breakout is no claim: a generation without it deletes nothing.
	for _, claim := range d.Ownership.Claims {
		if strings.HasPrefix(claim, "Breakout/") {
			t.Errorf("claim %s", claim)
		}
	}
	sc.Spec.Breakouts[0].ChildAdminState = ""
	if _, err := Translate(sc, 0, nil); err == nil {
		t.Error("a breakout without an admin state was accepted")
	}
}

// Without the group in the write ceiling, nothing of a generation with
// breakouts is applied, and the switchlet does not report the capability.
func TestBreakoutsNeedTheWriteCeiling(t *testing.T) {
	sc := vlanSwitchConfig()
	sc.Spec.Breakouts = []api.SwitchConfigBreakout{{Port: "Ethernet0", Mode: "4x25G", ChildAdminState: api.AdminStateDown}}
	for _, allowed := range []bool{false, true} {
		s := &Switchlet{cfg: Config{Breakouts: allowed}}
		d, refused, err := s.derive(t.Context(), sc, nil)
		if err != nil || (d != nil) != allowed || (refused == nil) != allowed {
			t.Fatalf("breakouts %v: %v, %+v, %v", allowed, d, refused, err)
		}
		if !allowed && (refused.reason != ReasonNotSupportedBySwitchlet || !strings.Contains(refused.message, "does not have the group breakout")) {
			t.Fatalf("%+v", refused)
		}
		st := &api.SwitchConfigStatus{}
		s.base(st)
		if slices.Contains(st.Driver.Capabilities, api.SwitchConfigCapabilityBreakout) != allowed {
			t.Fatalf("breakouts %v: capabilities %v", allowed, st.Driver.Capabilities)
		}
	}
	// Without breakouts, such a switchlet applies the generation.
	sc.Spec.Breakouts = nil
	if d, refused, err := (&Switchlet{}).derive(t.Context(), sc, nil); err != nil || d == nil || refused != nil {
		t.Fatal(refused, err)
	}
}
