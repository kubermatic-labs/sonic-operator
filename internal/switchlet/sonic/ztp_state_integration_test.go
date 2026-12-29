//go:build integration

// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"testing"

	"github.com/redis/go-redis/v9"
)

func TestZTPState(t *testing.T) {
	t.Parallel()
	db := newVLANRedis(t)
	m := &SonicBackend{redisAddr: db.Options().Addr, clientPool: map[string]*redis.Client{"CONFIG_DB": db}}
	for _, step := range []struct {
		cmd            []any
		active, loaded bool
	}{
		{[]any{"DEL", "ZTP|mode", "CONFIG_DB_INITIALIZED"}, false, false},
		{[]any{"SET", "CONFIG_DB_INITIALIZED", "1"}, false, true},
		{[]any{"HSET", "ZTP|mode", "profile", "active", "ipv4", "true"}, true, true},
		{[]any{"DEL", "ZTP|mode"}, false, true},
	} {
		if err := db.Do(t.Context(), step.cmd...).Err(); err != nil {
			t.Fatal(err)
		}
		if active, loaded, err := m.ZTPState(t.Context()); err != nil || active != step.active || loaded != step.loaded {
			t.Errorf("after %v: active %v, loaded %v, %v", step.cmd, active, loaded, err)
		}
	}
}
