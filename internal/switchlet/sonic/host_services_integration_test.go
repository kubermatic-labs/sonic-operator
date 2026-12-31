//go:build integration

// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"maps"
	"path/filepath"
	"testing"

	"github.com/redis/go-redis/v9"

	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/host"
)

// The time zone is written and removed in Redis without touching another field
// of DEVICE_METADATA|localhost, and a change of the zone by somebody else
// between the read and the write stops the write.
func TestHostServicesWriteInRedis(t *testing.T) {
	db, ctx := newVLANRedis(t), t.Context()
	metadata := map[string]string{"hostname": "leaf", "mac": "02:00:00:00:00:01", "platform": "x86_64"}
	if err := db.HSet(ctx, "DEVICE_METADATA|localhost", metadata).Err(); err != nil {
		t.Fatal(err)
	}
	n := (&SonicBackend{clientPool: map[string]*redis.Client{"CONFIG_DB": db}, artifactStateDir: filepath.Join(t.TempDir(), "none")}).NewHostNative()
	before, err := n.Load(ctx)
	if err != nil || len(before["DEVICE_METADATA"]) != 0 {
		t.Fatalf("%v %v", before, err)
	}
	after := host.Database{"DEVICE_METADATA": {"localhost": {"timezone": "Europe/Berlin"}}, "SYSLOG_SERVER": {"192.0.2.10": {"port": "1514"}}, "DNS_NAMESERVER": {"192.0.2.53": {"NULL": "NULL"}}}
	if err := n.CAS(ctx, before, after); err != nil {
		t.Fatal(err)
	}
	want := maps.Clone(metadata)
	want["timezone"] = "Europe/Berlin"
	if got := db.HGetAll(ctx, "DEVICE_METADATA|localhost").Val(); !maps.Equal(got, want) {
		t.Fatalf("%v", got)
	}
	if got := db.HGetAll(ctx, "SYSLOG_SERVER|192.0.2.10").Val(); !maps.Equal(got, map[string]string{"port": "1514"}) {
		t.Fatalf("%v", got)
	}
	if err := n.CAS(ctx, before, before); err == nil {
		t.Fatal("a write from a stale read is accepted")
	}
	if err := n.CAS(ctx, after, before); err != nil {
		t.Fatal(err)
	}
	if got := db.HGetAll(ctx, "DEVICE_METADATA|localhost").Val(); !maps.Equal(got, metadata) {
		t.Fatalf("%v", got)
	}
	if got := db.Keys(ctx, "*").Val(); len(got) != 1 {
		t.Fatalf("%v", got)
	}
}
