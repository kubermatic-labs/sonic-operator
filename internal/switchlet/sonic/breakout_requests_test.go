// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
)

func TestChangedPortBreakouts(t *testing.T) {
	m := readonlyBreakout(t, breakoutTestPlatform(), breakoutTestDB())
	request := func(port, mode string) swtypes.PortBreakoutRequest {
		return swtypes.PortBreakoutRequest{Port: port, Mode: mode, ChildAdminState: "down"}
	}
	// A parent port without a BREAKOUT_CFG row changes too: the snapshot
	// refuses it.
	got, err := m.ChangedPortBreakouts(t.Context(), []swtypes.PortBreakoutRequest{request("Ethernet4", breakoutWhole), request("Ethernet0", breakoutSplit)})
	if err != nil || !slices.Equal(got, []string{"Ethernet0", "Ethernet4"}) {
		t.Fatal(got, err)
	}
	if got, err = m.ChangedPortBreakouts(t.Context(), []swtypes.PortBreakoutRequest{request("Ethernet0", breakoutWhole)}); err != nil || len(got) != 0 {
		t.Fatal(got, err)
	}
	if _, err = m.ChangedPortBreakouts(t.Context(), []swtypes.PortBreakoutRequest{request("etp1", breakoutWhole)}); err == nil {
		t.Fatal("an alias was accepted")
	}
}

func TestObservePortBreakout(t *testing.T) {
	for name, tc := range map[string]struct {
		change                     func(db vlanChangeDB, m *SonicBackend)
		mode                       string
		config, running, persisted bool
		message                    string
	}{
		"in place":      {nil, breakoutSplit, true, true, true, ""},
		"another mode":  {nil, breakoutWhole, false, false, false, "BREAKOUT_CFG|Ethernet0 is not exactly the mode"},
		"unknown mode":  {nil, "8x10G", false, false, false, "does not offer the mode 8x10G"},
		"missing child": {func(db vlanChangeDB, _ *SonicBackend) { delete(db, "PORT|Ethernet2") }, breakoutSplit, false, false, false, "PORT|Ethernet2 of the mode"},
		"other lanes":   {func(db vlanChangeDB, _ *SonicBackend) { db["PORT|Ethernet2"]["lanes"] = "77" }, breakoutSplit, false, false, false, "PORT|Ethernet2 has lanes"},
		"foreign port on its lanes": {func(db vlanChangeDB, _ *SonicBackend) { db["PORT|Ethernet99"] = map[string]string{"lanes": "50"} },
			breakoutSplit, false, false, false, "PORT|Ethernet99 uses lanes"},
		// A SwitchInterface may set the speed of a child port.
		"another speed": {func(db vlanChangeDB, _ *SonicBackend) { db["PORT|Ethernet2"]["speed"] = "10000" }, breakoutSplit, true, true, true, ""},
		"not running": {func(_ vlanChangeDB, m *SonicBackend) {
			m.verifyBreakoutRuntime = func(context.Context, *breakoutPlatform, vlanChangeDB) error { return errors.New("no port") }
		}, breakoutSplit, true, false, true, "not in effect: no port"},
		"not saved": {func(_ vlanChangeDB, m *SonicBackend) {
			saved := savedJSON(t, breakoutTestDB())
			m.readSavedPortConfig = func() ([]byte, error) { return saved, nil }
		}, breakoutSplit, true, true, false, "not saved: "},
	} {
		t.Run(name, func(t *testing.T) {
			db := splitDB()
			m := readonlyBreakout(t, breakoutTestPlatform(), db)
			if tc.change != nil {
				tc.change(db, m)
			}
			got, err := m.ObservePortBreakout(t.Context(), swtypes.PortBreakoutRequest{Port: "Ethernet0", Mode: tc.mode, ChildAdminState: "down"})
			if err != nil {
				t.Fatal(err)
			}
			if !got.Exists || got.ConfigurationVerified != tc.config || got.RuntimeVerified != tc.running || got.PersistenceVerified != tc.persisted ||
				!strings.Contains(got.Message, tc.message) || (tc.message == "") != (got.Message == "") {
				t.Fatalf("%+v", got)
			}
		})
	}
}

// The speed that a generation set on a port of one parent does not stand in
// the way of the breakout of another one.
func TestPlanPortBreakoutIgnoresTheSpeedOfOtherParents(t *testing.T) {
	db := breakoutTestDB()
	db["BREAKOUT_CFG|Ethernet4"] = map[string]string{"brkout_mode": breakoutWhole}
	db["PORT|Ethernet4"]["speed"] = "40000"
	m := readonlyBreakout(t, breakoutTestPlatform(), db)
	m.resolveBreakout = func(_ context.Context, port string, _ map[string]string) (*breakoutPlatform, error) {
		if port == "Ethernet0" {
			return breakoutTestPlatform(), nil
		}
		return &breakoutPlatform{Port: "Ethernet4", Lanes: "53,54,55,56", DefaultMode: breakoutWhole, Modes: map[string]vlanChangeDB{
			breakoutWhole: {"Ethernet4": {"lanes": "53,54,55,56", "speed": "100000", "alias": "etp2", "index": "2", "subport": "0"}},
		}}, nil
	}
	requests := append(splitEthernet0(), swtypes.PortBreakoutRequest{Port: "Ethernet4", Mode: breakoutWhole, ChildAdminState: "down"})
	if _, err := planBreakout(t, m, requests, nil); err != nil {
		t.Fatal(err)
	}
	db["PORT|Ethernet4"]["lanes"] = "53"
	if _, err := planBreakout(t, m, requests, nil); err == nil || !strings.Contains(err.Error(), "breakout of Ethernet4 refused") {
		t.Fatal(err)
	}
}
