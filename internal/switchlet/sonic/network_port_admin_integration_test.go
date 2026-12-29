//go:build integration

// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"encoding/json"
	"maps"
	"reflect"
	"testing"

	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
	"github.com/redis/go-redis/v9"
)

// Real Redis and the production port planner exercise the shared write lock,
// full-CONFIG_DB fingerprint, saved-input callback and durable recovery together
// with an admin change made outside the operator. Only native file/save IO
// is injected; every saved snapshot is derived from this fixture's live PORT.
func TestNetworkPortForeignAdminAndPendingRecovery(t *testing.T) {
	m, db, _, _ := networkEngineFixture(t)
	m.planNetwork = nil
	for name, index := range map[string]int{"APPL_DB": 0, "ASIC_DB": 1, "COUNTERS_DB": 2} {
		opts := *db.Options()
		opts.DB = index
		rdb := redis.NewClient(&opts)
		t.Cleanup(func() { _ = rdb.Close() })
		m.clientPool[name] = rdb
	}
	seed := map[string]string{"speed": "1000", "mtu": "9100", "lanes": "1", "index": "1", "admin_status": "down", "alias": "preserve"}
	for _, row := range []struct {
		db, key string
		fields  map[string]string
	}{
		{"CONFIG_DB", "PORT|Ethernet0", seed},
		{"APPL_DB", "PORT_TABLE:Ethernet0", map[string]string{"speed": "1000", "mtu": "9100", "oper_status": "down"}},
		{"COUNTERS_DB", "COUNTERS_PORT_NAME_MAP", map[string]string{"Ethernet0": "oid:0x1000000000001"}},
		{"ASIC_DB", "ASIC_STATE:SAI_OBJECT_TYPE_PORT:oid:0x1000000000001", map[string]string{"SAI_PORT_ATTR_SPEED": "1000", "SAI_PORT_ATTR_MTU": "9122"}},
		{"ASIC_DB", "VIDTORID", map[string]string{"oid:0x1000000000001": "oid:0xabc"}},
	} {
		if err := m.clientPool[row.db].HSet(t.Context(), row.key, row.fields).Err(); err != nil {
			t.Fatal(err)
		}
	}
	savedFields := maps.Clone(seed)
	malformedSaved := false
	readSaved := func() ([]byte, error) {
		if malformedSaved {
			return []byte(`{"PORT":null}`), nil
		}
		return json.Marshal(map[string]any{"PORT": map[string]any{"Ethernet0": savedFields}})
	}
	m.readSavedPortConfig = readSaved
	ctx := noCommands(t)
	saves, wrongSavedSpeed := 0, false
	m.saveConfig = func(context.Context) *swtypes.Status {
		saves++
		var err error
		savedFields, err = db.HGetAll(ctx, "PORT|Ethernet0").Result()
		if err != nil {
			t.Fatal(err)
		}
		if wrongSavedSpeed {
			savedFields["speed"] = "10000"
		}
		return nil
	}
	r := &swtypes.NetworkRequest{Kind: "Port", OwnerID: "same-interface-uid", Spec: json.RawMessage(`{"nativeName":"Ethernet0","speed":1000,"mtu":9100}`)}
	if got, st := m.EnsureNetworkResource(ctx, r); st != nil || !got.PersistenceVerified || !got.RuntimeVerified || saves != 1 {
		t.Fatalf("port adoption: %+v %+v saves=%d", got, st, saves)
	}
	// "config interface startup" and "config save" on the switch.
	if err := db.HSet(ctx, "PORT|Ethernet0", "admin_status", "up").Err(); err != nil {
		t.Fatal(err)
	}
	if st := m.saveConfig(ctx); st != nil || saves != 2 {
		t.Fatalf("admin save after typed adoption: %+v saves=%d", st, saves)
	}
	want := maps.Clone(seed)
	want["admin_status"] = "up"
	if got, st := m.GetNetworkResource(ctx, r); st != nil || !got.ConfigurationVerified || !got.RuntimeVerified || got.PersistenceVerified {
		t.Fatalf("admin write must invalidate the old full-snapshot proof: %+v %+v", got, st)
	}
	if got, st := m.EnsureNetworkResource(ctx, r); st != nil || !got.PersistenceVerified || saves != 3 {
		t.Fatalf("admin-only change incorrectly invalidated port layout adoption: %+v %+v", got, st)
	}
	// A saved speed mismatch is not hidden by the matching admin state.
	savedFields["speed"] = "10000"
	if got, st := m.GetNetworkResource(ctx, r); st != nil || !got.ConfigurationVerified || !got.RuntimeVerified || got.PersistenceVerified {
		t.Fatalf("matching admin state hid saved typed-field drift: %+v %+v", got, st)
	}
	wrongSavedSpeed = true
	if got, st := m.EnsureNetworkResource(ctx, r); st == nil || !got.ConfigurationVerified || !got.RuntimeVerified || got.PersistenceVerified || saves != 4 {
		t.Fatalf("acknowledged wrong save must remain pending: %+v %+v", got, st)
	}
	// The pending network operation survives a process replacement.
	m = &SonicBackend{networkJournalDir: m.networkJournalDir, clientPool: m.clientPool, saveConfig: m.saveConfig, readSavedPortConfig: readSaved}
	if !hasPendingNetwork(t, m) || saves != 4 {
		t.Fatal("restart lost the pending typed persistence")
	}
	if live := db.HGetAll(ctx, "PORT|Ethernet0").Val(); !reflect.DeepEqual(live, want) {
		t.Fatal("unconfirmed save changed live configuration, or lost the foreign admin state")
	}
	wrongSavedSpeed = false
	if got, st := m.RecoverNetworkResource(ctx, r); st != nil || !got.PersistenceVerified || !got.RuntimeVerified || saves != 5 {
		t.Fatalf("saved callback recovery after restart: %+v %+v", got, st)
	}
	malformedSaved = true
	if got, st := m.GetNetworkResource(ctx, r); st == nil || got.PersistenceVerified || !got.ConfigurationVerified || !got.RuntimeVerified {
		t.Fatalf("malformed saved input did not fail independently: %+v %+v", got, st)
	}
	if _, st := m.EnsureNetworkResource(ctx, r); st == nil || saves != 5 {
		t.Fatal("invalid saved evidence bypassed no-op callback or triggered save")
	}
	if live := db.HGetAll(ctx, "PORT|Ethernet0").Val(); !reflect.DeepEqual(live, want) {
		t.Fatalf("recovery changed foreign fields: %v", live)
	}
}
