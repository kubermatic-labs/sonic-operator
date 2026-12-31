// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
)

const bfdPeerKey = "BGP_NEIGHBOR|default|192.0.2.2"

func bfdPeerRequest(state, bfd string) *swtypes.NetworkRequest {
	if bfd != "" {
		bfd = `,"bfd":` + bfd
	}
	return routingRequest("BGPPeer", `{"address":"192.0.2.2","remoteASN":65001,"addressFamilies":["ipv4Unicast"],"adminState":"`+state+`"`+bfd+`}`)
}

// bfdPeerDB has the peer of bfdPeerRequest without BFD, in the given state.
func bfdPeerDB(t *testing.T, state string) vlanChangeDB {
	t.Helper()
	db := routingDB()
	bgp, err := planNetworkBGP(db, routingRequest("BGP", `{"localASN":65000,"routerID":"192.0.2.1"}`))
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range bgp.Desired {
		db[k] = v
	}
	p, err := planNetworkBGPPeer(db, bfdPeerRequest("Down", ""))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := p.Desired[bfdPeerKey]["bfd"]; ok {
		t.Fatal("a peer that does not declare BFD manages it")
	}
	for k, v := range p.Desired {
		db[k] = v
	}
	db[bfdPeerKey]["admin_status"] = state
	return db
}

func TestBGPPeerBFDPlan(t *testing.T) {
	t.Parallel()
	const on, off = `{"enabled":true}`, `{"enabled":false}`
	for _, tc := range []struct {
		name, state, current string // in CONFIG_DB
		want, bfd            string // declared
		edit                 func(vlanChangeDB)
		value, refused       string
	}{
		{name: "on while down", state: "down", want: "Down", bfd: on, value: "true"},
		{name: "on while up", state: "up", want: "Up", bfd: on, value: "true"},
		{name: "off while up", state: "up", current: "true", want: "Up", bfd: off, value: "false"},
		{name: "unchanged", state: "up", current: "true", want: "Up", bfd: on, value: "true"},
		{name: "foreign BFD is left alone", state: "up", current: "true", want: "Up"},
		{name: "without enabled", state: "down", want: "Down", bfd: `{}`, refused: "bfd.enabled is required"},
		{name: "with the peer enabled", state: "down", want: "Up", bfd: on, refused: "stage peer policy while Down"},
		{name: "with the peer shut down", state: "up", want: "Down", bfd: on, refused: "shutdown peer in a separate operation"},
		{name: "with another change", state: "up", want: "Up", bfd: on, refused: "stage peer policy while Down",
			edit: func(db vlanChangeDB) { db["BGP_NEIGHBOR_AF|default|192.0.2.2|ipv4_unicast"]["max_prefix_limit"] = "5" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := bfdPeerDB(t, tc.state)
			if tc.current != "" {
				db[bfdPeerKey]["bfd"] = tc.current
			}
			if tc.edit != nil {
				tc.edit(db)
			}
			p, err := planNetworkBGPPeer(db, bfdPeerRequest(tc.want, tc.bfd))
			if tc.refused != "" {
				if err == nil || !strings.Contains(err.Error(), tc.refused) {
					t.Fatalf("got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := p.Desired[bfdPeerKey]["bfd"]; got != tc.value {
				t.Fatalf("bfd %q", got)
			}
			if err := validateNetworkFields("BGPPeer", p.Desired); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func bfdRun(config, daemons, sessions string) routingRead {
	return func(_ context.Context, c routingReadCommand) ([]byte, error) {
		switch c {
		case routingBGPConfig:
			return []byte(config), nil
		case routingBGPDaemons:
			return []byte(daemons), nil
		case routingBGPSummary:
			return []byte(`{}`), nil
		case routingBFDPeers:
			if sessions == "" {
				return nil, errors.New("bfdd is not running")
			}
			return []byte(sessions), nil
		}
		return nil, fmt.Errorf("unexpected command")
	}
}

func TestBGPPeerBFDPreflight(t *testing.T) {
	t.Parallel()
	const running, stopped = "bgpd RUNNING\nbfdd RUNNING", "bgpd RUNNING\nbfdd STOPPED"
	session := func(peer, vrf, status string) string {
		return fmt.Sprintf(`[{"peer":%q,"vrf":%q,"status":%q}]`, peer, vrf, status)
	}
	for _, tc := range []struct {
		name, daemons, sessions, current, desired string
		up                                        bool
		refused                                   string
	}{
		{name: "on", daemons: running, desired: "true", up: true},
		{name: "on without bfdd", daemons: stopped, desired: "true", refused: "needs bfdd"},
		{name: "off, session up", sessions: session("192.0.2.2", "default", "up"), current: "true", desired: "false", up: true, refused: "Set the peer to Down"},
		{name: "off, session starting", sessions: session("192.0.2.2", "default", "init"), current: "true", desired: "false", up: true, refused: "Set the peer to Down"},
		{name: "off, unknown state", sessions: session("192.0.2.2", "default", "new"), current: "true", desired: "false", up: true, refused: "Set the peer to Down"},
		{name: "off, two sessions", sessions: `[{"peer":"192.0.2.2","status":"up"},{"peer":"192.0.2.2","status":"down"}]`, current: "true", desired: "false", up: true, refused: "Set the peer to Down"},
		{name: "off, session down", sessions: session("192.0.2.2", "default", "down"), current: "true", desired: "false", up: true},
		{name: "off, session in another VRF", sessions: session("192.0.2.2", "VrfBlue", "up"), current: "true", desired: "false", up: true},
		{name: "off, no session", sessions: `[]`, current: "true", desired: "false", up: true},
		{name: "off, unreadable", current: "true", desired: "false", up: true, refused: "cannot be read"},
		{name: "off, not a list", sessions: `null`, current: "true", desired: "false", up: true, refused: "cannot be read"},
		{name: "off, peer down", sessions: session("192.0.2.2", "default", "up"), current: "true", desired: "false"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := bfdPreflight(t.Context(), bfdRun("", tc.daemons, tc.sessions), "default", "192.0.2.2", tc.current, tc.desired, tc.up)
			if (err == nil) != (tc.refused == "") || (err != nil && !strings.Contains(err.Error(), tc.refused)) {
				t.Fatalf("got %v", err)
			}
		})
	}
}

func TestBGPPeerBFDRuntime(t *testing.T) {
	t.Parallel()
	maxPrefixes := uint32(1000)
	name := routingExportName("default", "ipv4_unicast")
	const head = "router bgp 65000\n bgp router-id 192.0.2.1\n no bgp default ipv4-unicast\n neighbor 192.0.2.2 remote-as 65001\n"
	name6 := routingExportName("default", "ipv6_unicast")
	tail := " !\n address-family ipv4 unicast\n  neighbor 192.0.2.2 activate\n  neighbor 192.0.2.2 maximum-prefix 1000 100\n  neighbor 192.0.2.2 prefix-list " + name + " out\n exit-address-family\n!\nip prefix-list " + name + " seq 4294967295 deny 0.0.0.0/0 le 32\nipv6 prefix-list " + name6 + " seq 4294967295 deny ::/0 le 128\n"
	const daemons = "frrcfgd RUNNING\nbgpd RUNNING"
	on, off := true, false
	for _, tc := range []struct {
		name, line, daemons string
		bfd                 *routingPeerBFD
		want                bool
	}{
		{"on", " neighbor 192.0.2.2 bfd\n", "\nbfdd RUNNING", &routingPeerBFD{Enabled: &on}, true},
		{"on, not rendered", "", "\nbfdd RUNNING", &routingPeerBFD{Enabled: &on}, false},
		{"on, of a longer address", " neighbor 192.0.2.22 bfd\n", "\nbfdd RUNNING", &routingPeerBFD{Enabled: &on}, false},
		{"on without bfdd", " neighbor 192.0.2.2 bfd\n", "\nbfdd STOPPED", &routingPeerBFD{Enabled: &on}, false},
		{"off", "", "", &routingPeerBFD{Enabled: &off}, true},
		{"off, still there", " neighbor 192.0.2.2 bfd\n", "", &routingPeerBFD{Enabled: &off}, false},
		{"not declared", " neighbor 192.0.2.2 bfd\n", "", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			peer := &routingPeerSpec{VRF: "default", Address: "192.0.2.2", RemoteASN: 65001, AdminState: "Up", MaxPrefixes: &maxPrefixes, AddressFamilies: []string{"ipv4Unicast"}, BFD: tc.bfd}
			got, raw, err := observeRoutingBGP(t.Context(), bfdRun(head+tc.line+tail, daemons+tc.daemons, `[{"peer":"192.0.2.2","status":"down"}]`), "default", 65000, "192.0.2.1", nil, peer)
			if err != nil || got != tc.want {
				t.Fatalf("verified %v: %s %v", got, raw, err)
			}
			if reported := strings.Contains(string(raw), `"bfdState":"down"`); reported != (tc.bfd.field() == "true") {
				t.Fatalf("observed %s", raw)
			}
		})
	}
}

// A peer that no longer declares BFD turns it off only if its record has it.
func TestWithRecordedBFD(t *testing.T) {
	t.Parallel()
	recorded := &networkRecord{Fields: vlanChangeDB{bfdPeerKey: {"bfd": "true"}}}
	for _, tc := range []struct {
		name, bfd, want string
		record          *networkRecord
	}{
		{"new peer", "", "", nil},
		{"recorded without BFD", "", "", &networkRecord{Fields: vlanChangeDB{bfdPeerKey: {"asn": "65001"}}}},
		{"recorded with BFD", "", `{"enabled":false}`, recorded},
		{"still declared", `{"enabled":true}`, `{"enabled":true}`, recorded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := withRecordedBFD(bfdPeerRequest("Up", tc.bfd), tc.record)
			if err != nil {
				t.Fatal(err)
			}
			var spec struct {
				BFD json.RawMessage `json:"bfd"`
			}
			if err := json.Unmarshal(r.Spec, &spec); err != nil || string(spec.BFD) != tc.want {
				t.Fatalf("%s %v", r.Spec, err)
			}
		})
	}
}

// The timers written for a peer must be those that FRR uses for it already.
func TestBFDTimersPreflight(t *testing.T) {
	t.Parallel()
	const peer = " neighbor 192.0.2.2 remote-as 65001\n"
	for name, tc := range map[string]struct {
		config, vrf, write, refused string
	}{
		"defaults":                  {config: "frr defaults traditional\nrouter bgp 65000\n" + peer, write: "60 180"},
		"instance":                  {config: "frr defaults traditional\nrouter bgp 65000\n timers bgp 3 9\n" + peer, write: "3 9"},
		"instance keepalive capped": {config: "frr defaults traditional\nrouter bgp 65000\n timers bgp 60 30\n", write: "10 30"},
		"set in FRR only":           {config: "frr defaults traditional\nrouter bgp 65000\n timers bgp 3 9\n" + peer, write: "60 180", refused: "in FRR are 3 9"},
		"no hold time in FRR":       {config: "frr defaults traditional\nrouter bgp 65000\n timers bgp 0 0\n", write: "60 180", refused: "in FRR are 0 0"},
		"other profile":             {config: "frr defaults datacenter\nrouter bgp 65000\n" + peer, write: "60 180", refused: "are unknown"},
		"other profile, set":        {config: "frr defaults datacenter\nrouter bgp 65000\n timers bgp 60 180\n", write: "60 180"},
		"another VRF":               {config: "frr defaults traditional\nrouter bgp 65000\n timers bgp 3 9\n!\nrouter bgp 65000 vrf VrfA\n" + peer, vrf: "VrfA", write: "60 180"},
		"unreadable":                {refused: "no FRR"},
	} {
		t.Run(name, func(t *testing.T) {
			run := func(context.Context, routingReadCommand) ([]byte, error) {
				if tc.config == "" {
					return nil, errors.New("no FRR")
				}
				return []byte(tc.config), nil
			}
			vrf := tc.vrf
			if vrf == "" {
				vrf = "default"
			}
			keepalive, holdtime, _ := strings.Cut(tc.write, " ")
			err := bfdTimersPreflight(t.Context(), run, vrf, "192.0.2.2", map[string]string{"keepalive": keepalive, "holdtime": holdtime})
			if (err == nil) != (tc.refused == "") || err != nil && !strings.Contains(err.Error(), tc.refused) {
				t.Fatalf("got %v, want %q", err, tc.refused)
			}
		})
	}
}
