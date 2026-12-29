//go:build integration

// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"reflect"
	"strings"
	"testing"

	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
	"github.com/redis/go-redis/v9"
)

func scriptSeed(t *testing.T, db *redis.Client) {
	t.Helper()
	for key, fields := range map[string]map[string]string{
		"VLAN|Vlan100":                  {"vlanid": "100"},
		"VLAN_MEMBER|Vlan100|Ethernet0": {"tagging_mode": "untagged"},
		"VLAN_MEMBER|Vlan100|Ethernet4": {"tagging_mode": "tagged"},
		"PORT|Ethernet0":                {"alias": "keep"},
		"PORT|Ethernet4":                {"alias": "keep"},
		"PORT|Ethernet8":                {"alias": "keep"},
		"SECRET|unrelated":              {"password": "never-expose-this-secret"},
	} {
		if err := db.HSet(t.Context(), key, fields).Err(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestConfigDBInitializationMarkerRejectUnsafe(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		command []any
	}{
		{"zero", []any{"SET", "CONFIG_DB_INITIALIZED", "0"}},
		{"noncanonical value", []any{"SET", "CONFIG_DB_INITIALIZED", "01"}},
		{"hash sentinel collision", []any{"HSET", "CONFIG_DB_INITIALIZED", "__sonic_string__", "1"}},
		{"list", []any{"RPUSH", "CONFIG_DB_INITIALIZED", "1"}},
		{"expiration", []any{"SET", "CONFIG_DB_INITIALIZED", "1", "PX", "3600000"}},
		{"unrelated string", []any{"SET", "SECRET|opaque", "never-expose-this-secret"}},
		{"marker prefix", []any{"SET", "CONFIG_DB_INITIALIZED_EXTRA", "1"}},
		{"marker case", []any{"SET", "config_db_initialized", "1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db := newVLANRedis(t)
			scriptSeed(t, db)
			m := &SonicBackend{clientPool: map[string]*redis.Client{"CONFIG_DB": db}}
			_, raw, err := m.vlanChangeSnapshot(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if err := db.Do(t.Context(), tc.command...).Err(); err != nil {
				t.Fatal(err)
			}
			if snapshot, exposed, err := m.vlanChangeSnapshot(t.Context()); err == nil || snapshot != nil || exposed != "" {
				t.Fatalf("unsafe snapshot=%v raw=%q err=%v", snapshot, exposed, err)
			}
			applied, err := m.casVLANChange(t.Context(), raw, nil, vlanChangeDB{"VLAN|Vlan200": {"vlanid": "200"}})
			if err == nil || applied {
				t.Fatalf("unsafe CAS applied=%v err=%v", applied, err)
			}
			if exists, err := db.Exists(t.Context(), "VLAN|Vlan200").Result(); err != nil || exists != 0 {
				t.Fatalf("rejected CAS wrote target: exists=%d err=%v", exists, err)
			}
		})
	}
}

func TestConfigDBInitializationMarkerCAS(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		command []any
	}{
		{"unchanged", nil},
		{"changed value", []any{"SET", "CONFIG_DB_INITIALIZED", "0"}},
		{"changed type", []any{"EVAL", "redis.call('DEL', KEYS[1]); return redis.call('HSET', KEYS[1], '__sonic_string__', '1')", 1, "CONFIG_DB_INITIALIZED"}},
		{"added expiration", []any{"PEXPIRE", "CONFIG_DB_INITIALIZED", "3600000"}},
		{"removed", []any{"DEL", "CONFIG_DB_INITIALIZED"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db := newVLANRedis(t)
			scriptSeed(t, db)
			if err := db.Set(t.Context(), "CONFIG_DB_INITIALIZED", "1", 0).Err(); err != nil {
				t.Fatal(err)
			}
			m := &SonicBackend{clientPool: map[string]*redis.Client{"CONFIG_DB": db}}
			snapshot, raw, err := m.vlanChangeSnapshot(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if tc.command != nil {
				if err := db.Do(t.Context(), tc.command...).Err(); err != nil {
					t.Fatal(err)
				}
			}
			from := vlanChangeDB{}
			for key, fields := range snapshot {
				if key == "VLAN|Vlan100" || strings.HasPrefix(key, "VLAN_MEMBER|Vlan100|") {
					from[key] = fields
				}
			}
			to := vlanMembershipRows(&swtypes.VLAN{ID: 100, Members: []swtypes.VLANMember{{InterfaceName: "Ethernet4", TaggingMode: "untagged"}, {InterfaceName: "Ethernet8", TaggingMode: "tagged"}}})
			applied, err := m.casVLANChange(t.Context(), raw, from, to)
			if tc.command == nil {
				if err != nil || !applied {
					t.Fatalf("stable marker CAS applied=%v err=%v", applied, err)
				}
				return
			}
			if applied {
				t.Fatal("CAS accepted changed marker")
			}
			for key, fields := range from {
				got, err := db.HGetAll(t.Context(), key).Result()
				if err != nil || !reflect.DeepEqual(got, fields) {
					t.Fatalf("rejected CAS changed %s: fields=%v err=%v", key, got, err)
				}
			}
			if exists, err := db.Exists(t.Context(), "VLAN_MEMBER|Vlan100|Ethernet8").Result(); err != nil || exists != 0 {
				t.Fatalf("rejected CAS added member: exists=%d err=%v", exists, err)
			}
		})
	}
}
