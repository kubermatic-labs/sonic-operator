// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn"
)

// The checks of a slow switch count against the shared wait, and a check that
// the end of the transaction's time cut short does not hide what the switch
// was not ready for.
func TestNetworkPreflightOnASlowSwitch(t *testing.T) {
	t.Parallel()
	down := networkNotReadyError{errors.New("underlay egress Ethernet0 has no actual carrier")}
	broken := errors.New("unreviewed frrcfgd")
	for _, tc := range []struct {
		name    string
		probe   time.Duration
		results []error // the last one repeats
		want    error
		looks   int
		most    time.Duration
	}{
		{"fast", 0, []error{down}, down, 16, 16 * time.Second},
		{"slow", 2500 * time.Millisecond, []error{down}, down, 5, 20 * time.Second},
		{"one check takes the whole wait", 20 * time.Second, []error{down}, down, 2, 41 * time.Second},
		{"the second check is cut short", 30 * time.Second, []error{down}, down, 2, 45 * time.Second},
		{"the only check is cut short", 50 * time.Second, []error{down}, context.DeadlineExceeded, 1, 45 * time.Second},
		{"a probe error", 2 * time.Second, []error{down, broken}, broken, 6, 20 * time.Second},
		{"a probe error, then cut short", 21 * time.Second, []error{broken}, broken, 2, 45 * time.Second},
		{"converged", 2 * time.Second, []error{down, nil}, nil, 2, 5 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(txn.Within(t.Context()), 45*time.Second)
				defer cancel()
				looks := 0
				p := &networkPlan{Preflight: func(ctx context.Context, _ *SonicBackend) error {
					looks++
					select {
					case <-ctx.Done():
						return fmt.Errorf("EVPN read-only probe failed: %w", ctx.Err())
					case <-time.After(tc.probe):
						return tc.results[min(looks, len(tc.results))-1]
					}
				}}
				start := time.Now()
				err := (&SonicBackend{txnPreflightWait: networkPreflightWait}).networkPreflight(ctx, p)
				if !errors.Is(err, tc.want) || errors.Is(err, errNetworkNotReady) != errors.Is(tc.want, errNetworkNotReady) {
					t.Errorf("got %v, want %v", err, tc.want)
				}
				if took := time.Since(start); looks != tc.looks || took > tc.most {
					t.Errorf("%d checks in %s, want %d in at most %s", looks, took, tc.looks, tc.most)
				}
			})
		})
	}
}

// An error of the check itself is reported also when the time has run out.
func TestNetworkPreflightReportsAProbeErrorAtTheDeadline(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(txn.Within(t.Context()), 5*time.Second)
		defer cancel()
		looks := 0
		p := &networkPlan{Preflight: func(ctx context.Context, _ *SonicBackend) error {
			if looks++; looks == 1 {
				return networkNotReadyError{errors.New("no carrier")}
			}
			<-ctx.Done()
			return errors.New("unreviewed frrcfgd")
		}}
		err := (&SonicBackend{txnPreflightWait: networkPreflightWait}).networkPreflight(ctx, p)
		if err == nil || !strings.Contains(err.Error(), "unreviewed frrcfgd") {
			t.Fatalf("got %v", err)
		}
	})
}
