// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"

	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
)

func TestBGPState(t *testing.T) {
	t.Parallel()
	got := bgpState(vlanChangeDB{
		"BGP_GLOBALS|VrfA":                               {"local_asn": "65001"},
		"BGP_GLOBALS_AF|default|ipv4_unicast":            {"NULL": "NULL"},
		"BGP_NEIGHBOR|default|2001:db8::2":               {"admin_status": "down"},
		"BGP_NEIGHBOR|VrfA|192.0.2.2":                    {"asn": "65002"},
		"BGP_NEIGHBOR_AF|default|2001:db8::2|l2vpn_evpn": {"admin_status": "up"},
		"BGP_NEIGHBOR_AF|default|192.0.2.9|ipv4_unicast": {"admin_status": "up"},
		"PORT|Ethernet0":                                 {"admin_status": "up"},
	})
	// A row without a status is enabled in SONiC: never taken for a peer
	// that can be staged.
	want := &swtypes.BGPState{Instances: map[string]bool{"VrfA": true},
		Peers:     map[string]string{"default|2001:db8::2": "down", "VrfA|192.0.2.2": "up"},
		EVPNPeers: map[string]string{"default|2001:db8::2": "up"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%+v", got)
	}
}

func TestPeersToStop(t *testing.T) {
	t.Parallel()
	const key, af = "BGP_NEIGHBOR|default|192.0.2.2", "BGP_NEIGHBOR_AF|default|192.0.2.2|ipv4_unicast"
	up, down := map[string]string{"admin_status": "up"}, map[string]string{"admin_status": "down"}
	filter := map[string]string{"prefix_list_out": "p"}
	for _, tc := range []struct {
		name     string
		from, to vlanChangeDB
		stop     bool
	}{
		{"created", vlanChangeDB{key: up, af: filter}, vlanChangeDB{}, true},
		{"created shut down", vlanChangeDB{key: down, af: filter}, vlanChangeDB{}, false},
		{"completed and enabled", vlanChangeDB{key: up, af: filter}, vlanChangeDB{key: down}, true},
		{"only enabled", vlanChangeDB{key: up, af: filter}, vlanChangeDB{key: down, af: filter}, false},
		{"enabled before", vlanChangeDB{key: up, af: filter}, vlanChangeDB{key: up}, false},
	} {
		if got := peersToStop(tc.from, tc.to); slices.Equal(got, []string{key}) != tc.stop || (len(got) > 0) != tc.stop {
			t.Errorf("%s: %v", tc.name, got)
		}
	}
}

func TestFRRPeersStopped(t *testing.T) {
	t.Parallel()
	const config = "router bgp 65001\n neighbor 192.0.2.2 remote-as 65002\n neighbor 192.0.2.2 shutdown\n neighbor 192.0.2.3 remote-as 65002\n address-family ipv4 unicast\n  neighbor 192.0.2.2 activate\n exit-address-family\nexit\nrouter bgp 65001 vrf VrfA\n neighbor 192.0.2.2 remote-as 65002\nexit\n"
	for peer, want := range map[string]bool{"default|192.0.2.2": true, "default|192.0.2.3": false, "VrfA|192.0.2.2": false, "default|192.0.2.4": true} {
		if frrPeersStopped(config, []string{"BGP_NEIGHBOR|" + peer}) != want {
			t.Errorf("%s: want stopped %v", peer, want)
		}
	}
}

func TestSharedReads(t *testing.T) {
	t.Parallel()
	calls := 0
	var fail error
	read := func() ([]byte, error) { calls++; return []byte("x"), fail }
	try := func(ctx context.Context, want int) {
		t.Helper()
		calls = 0
		for range 2 {
			_, _ = sharedRead(ctx, "a", read)
		}
		if calls != want {
			t.Fatalf("%d reads, want %d", calls, want)
		}
	}
	try(t.Context(), 2)
	ctx := WithSharedReads(t.Context())
	fail = errors.New("no answer")
	try(ctx, 2)
	fail = nil
	try(ctx, 1)
	try(ctx, 0)
	forgetSharedReads(ctx)
	try(ctx, 1)
	try(WithSharedReads(ctx), 1)

	// Only the identity is shared for the writes of a whole generation.
	ctx = WithSharedIdentity(t.Context())
	try(ctx, 2)
	calls = 0
	for range 2 {
		_, _ = sharedIdentity(ctx, "a", read)
	}
	if calls != 1 {
		t.Fatalf("%d reads of the identity", calls)
	}
}
