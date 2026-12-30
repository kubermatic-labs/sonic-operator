//go:build integration

// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

// SONiC's daemons take the rows of a change over in the order of their keyspace
// events. frrcfgd needs the BGP instance, its address families and the prefix
// sets before the rows that belong to them, and until those are removed.
func TestConfigDBChangeEventOrder(t *testing.T) {
	ctx := t.Context()
	db := newVLANRedis(t)
	m := &SonicBackend{clientPool: map[string]*redis.Client{"CONFIG_DB": db}}
	if err := db.ConfigSet(ctx, "notify-keyspace-events", "KEA").Err(); err != nil {
		t.Fatal(err)
	}
	const prefix = "__keyspace@4__:"
	events := db.PSubscribe(ctx, prefix+"*")
	defer func() { _ = events.Close() }()
	if _, err := events.Receive(ctx); err != nil {
		t.Fatal(err)
	}
	row := map[string]string{"a": "b"}
	children := []string{
		"BGP_GLOBALS_AF_NETWORK|default|ipv4_unicast|10.0.1.0/24", "BGP_GLOBALS_EVPN_VNI_RT|default|l2vpn_evpn|10|65000:10",
		"BGP_GLOBALS_EVPN_VNI|default|l2vpn_evpn|10", "BGP_NEIGHBOR_AF|default|192.0.2.2|ipv4_unicast",
		"BGP_NEIGHBOR|default|192.0.2.2", "PREFIX|P|1|10.0.1.0/24|exact",
	}
	rows := vlanChangeDB{"BGP_GLOBALS|default": row, "BGP_GLOBALS_AF|default|l2vpn_evpn": row, "PREFIX_SET|P": row}
	for _, key := range children {
		rows[key] = row
	}
	change := func(from, to vlanChangeDB, want []string) {
		t.Helper()
		_, raw, err := m.vlanChangeSnapshot(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if ok, err := m.casVLANChange(ctx, raw, from, to); err != nil || !ok {
			t.Fatalf("not written: %v", err)
		}
		var got []string
		for len(got) < len(want) {
			select {
			case e := <-events.Channel():
				if key := strings.TrimPrefix(e.Channel, prefix); !slices.Contains(got, key) {
					got = append(got, key)
				}
			case <-time.After(10 * time.Second):
				t.Fatalf("only %d of %d rows changed: %q", len(got), len(want), got)
			}
		}
		if !slices.Equal(got, want) {
			t.Errorf("\n got %q\nwant %q", got, want)
		}
	}
	change(nil, rows, append([]string{"BGP_GLOBALS|default", "BGP_GLOBALS_AF|default|l2vpn_evpn", "PREFIX_SET|P"}, children...))
	change(rows, nil, append(slices.Clone(children), "BGP_GLOBALS_AF|default|l2vpn_evpn", "PREFIX_SET|P", "BGP_GLOBALS|default"))
}
