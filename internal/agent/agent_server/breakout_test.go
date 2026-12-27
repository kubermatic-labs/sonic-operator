// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package agent_server

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

type breakoutJournalBackend struct {
	dir   string
	err   error
	calls int
}

func (b *breakoutJournalBackend) ConfigureBreakoutJournal(dir string) error {
	b.dir = dir
	b.calls++
	return b.err
}

func TestConfigureBreakoutJournal(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name            string
		dir             string
		allow, readOnly bool
		backendErr      error
		wantError       string
		wantCalls       int
	}{
		{name: "disabled"},
		{name: "read-only", allow: true, readOnly: true},
		{name: "enabled requires directory", allow: true, wantError: "--breakout-journal-dir"},
		{name: "relative directory", dir: "relative", allow: true, wantError: "absolute"},
		{name: "enabled", dir: "/private/journal", allow: true, wantCalls: 1},
		{name: "read-only recovery inspection", dir: "/private/journal", readOnly: true, wantCalls: 1},
		{name: "backend rejects permissions", dir: "/private/journal", allow: true, backendErr: errors.New("directory is not private"), wantError: "directory is not private", wantCalls: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			b := &breakoutJournalBackend{err: tt.backendErr}
			err := configureBreakoutJournal(b, tt.dir, tt.allow, tt.readOnly)
			if tt.wantError == "" && err != nil || tt.wantError != "" && (err == nil || !strings.Contains(err.Error(), tt.wantError)) {
				t.Fatalf("error=%v, want %q", err, tt.wantError)
			}
			if tt.backendErr != nil && !errors.Is(err, tt.backendErr) {
				t.Fatalf("lost backend error: %v", err)
			}
			if b.calls != tt.wantCalls || b.calls > 0 && b.dir != tt.dir {
				t.Fatalf("unexpected configuration: %+v", b)
			}
		})
	}
	if err := configureBreakoutJournal(struct{}{}, "/private/journal", true, false); err == nil {
		t.Fatal("unsupported backend accepted")
	}
}

// kubermatic-labs/sonic-operator#190 F3: the breakout recovery retries,
// with a growing wait and without a cap, until the rollback finishes.
func TestBreakoutRecoveryRetriesWithoutCap(t *testing.T) {
	attempts := 0
	var waits []time.Duration
	retryBreakoutRecovery(t.Context(), func(context.Context) (bool, error) {
		attempts++
		if attempts <= 100 {
			return false, fmt.Errorf("held back")
		}
		return true, nil
	}, func(_ context.Context, d time.Duration) error { waits = append(waits, d); return nil })
	if attempts != 101 || len(waits) != 100 {
		t.Fatalf("attempts %d, waits %d", attempts, len(waits))
	}
	if waits[0] != 10*time.Second || waits[1] != 20*time.Second || waits[99] != 5*time.Minute {
		t.Fatalf("backoff %v %v %v", waits[0], waits[1], waits[99])
	}
	for _, d := range waits {
		if d > 5*time.Minute {
			t.Fatalf("wait %v above the cap", d)
		}
	}
}
