//go:build integration

// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

type vlanRedisHook struct {
	before func(context.Context)
	after  func() error
}

func (h *vlanRedisHook) DialHook(next redis.DialHook) redis.DialHook { return next }
func (h *vlanRedisHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}
func (h *vlanRedisHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if cmd.Name() == "eval" && h.before != nil {
			h.before(ctx)
		}
		err := next(ctx, cmd)
		if cmd.Name() == "eval" && err == nil && h.after != nil {
			return h.after()
		}
		return err
	}
}

// Use a disposable real Redis so the atomicity tests exercise Redis itself,
// not a Go reimplementation of Lua or WATCH semantics. Never use a host DB.
func newVLANRedis(t *testing.T) *redis.Client {
	t.Helper()
	if server := os.Getenv("SONIC_TEST_REDIS_SERVER"); server != "" {
		return newLocalNetworkRedis(t, server)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "docker", "run", "--rm", "-d", "-p", "127.0.0.1::6379", "redis:7-alpine", "redis-server", "--save", "", "--appendonly", "no").CombinedOutput()
	if err != nil {
		t.Fatalf("start disposable Redis (integration tests require Docker): %v: %s", err, out)
	}
	id := strings.TrimSpace(string(out))
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if out, err := exec.CommandContext(ctx, "docker", "stop", id).CombinedOutput(); err != nil {
			t.Errorf("stop Redis %s: %v: %s", id, err, out)
		}
	})
	out, err = exec.CommandContext(ctx, "docker", "port", id, "6379/tcp").CombinedOutput()
	if err != nil {
		t.Fatalf("Redis port: %v: %s", err, out)
	}
	rdb := redis.NewClient(&redis.Options{Addr: strings.TrimSpace(string(out)), DB: 4, MaxRetries: -1, ContextTimeoutEnabled: true})
	t.Cleanup(func() { _ = rdb.Close() })
	for rdb.Ping(ctx).Err() != nil {
		if ctx.Err() != nil {
			t.Fatal("Redis did not become ready")
		}
		time.Sleep(10 * time.Millisecond)
	}
	return rdb
}
