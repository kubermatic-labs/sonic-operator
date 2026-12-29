// SPDX-License-Identifier: Apache-2.0

package server

import (
	"errors"
	"strings"
	"testing"
	"time"

	swerrors "github.com/kubermatic-labs/sonic-operator/internal/switchlet/errors"
	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
)

// A generation must take effect, not only reach CONFIG_DB, and it must leave
// the core daemons running.
func TestSwitchConfigTransactionVerifiesRuntime(t *testing.T) {
	never := func() (bool, *swtypes.Status) { return false, nil }
	// after answers with first until it was asked n times; the first call is
	// the observation that follows the write.
	after := func(n int, first func() (bool, *swtypes.Status)) func() (bool, *swtypes.Status) {
		calls := 0
		return func() (bool, *swtypes.Status) {
			if calls++; calls <= n {
				return first()
			}
			return true, nil
		}
	}
	// unknownFirst fails the read before the generation.
	unknownFirst := func() func() (bool, *swtypes.Status) {
		calls := 0
		return func() (bool, *swtypes.Status) {
			if calls++; calls == 1 {
				return false, swerrors.NewErrorStatus(swerrors.SERVER_ERROR, "probe timed out")
			}
			return false, nil
		}
	}
	daemons := func(later map[string]string, err error) func() (map[string]string, error) {
		calls := 0
		return func() (map[string]string, error) {
			if calls++; calls == 1 {
				return map[string]string{"swss.service": "1", "bgp.service": "1"}, nil
			}
			return later, err
		}
	}
	for _, tc := range []struct {
		name    string
		kind    string
		runtime func() (bool, *swtypes.Status)
		before  bool // configured before the generation
		daemons func() (map[string]string, error)
		wait    time.Duration
		want    uint32
		message string
	}{
		{name: "in effect", kind: "VRF", want: swerrors.CONFIRMATION_REQUIRED},
		{name: "never in effect", kind: "VRF", runtime: never, want: swerrors.ROLLED_BACK, message: "VRF/a: configured, but not in effect"},
		{name: "in effect after a while", kind: "VRF", runtime: after(2, never), wait: 5 * time.Second, want: swerrors.CONFIRMATION_REQUIRED},
		{name: "in effect at the second look, after the wait", kind: "VRF", runtime: after(2, never), want: swerrors.CONFIRMATION_REQUIRED},
		{name: "unknown before the generation", kind: "VRF", runtime: unknownFirst(), before: true, want: swerrors.ROLLED_BACK, message: "VRF/a: configured, but not in effect"},
		{name: "a route without a next hop is only reported", kind: "StaticRoute", runtime: never, want: swerrors.CONFIRMATION_REQUIRED},
		{name: "broken before the generation", kind: "VRF", runtime: never, before: true, want: swerrors.CONFIRMATION_REQUIRED},
		{name: "daemon stopped", kind: "VRF", daemons: daemons(map[string]string{"bgp.service": "1"}, nil), want: swerrors.ROLLED_BACK, message: "swss.service stopped running"},
		{name: "daemon restarted", kind: "VRF", daemons: daemons(map[string]string{"swss.service": "2", "bgp.service": "1"}, nil), wait: time.Minute, want: swerrors.ROLLED_BACK, message: "swss.service restarted"},
		{name: "daemon health lost", kind: "VRF", daemons: daemons(nil, errors.New("bus gone")), want: swerrors.ROLLED_BACK, message: "bus gone"},
		{name: "daemon health never known", kind: "VRF", daemons: func() (map[string]string, error) { return nil, errors.New("no bus") }, want: swerrors.CONFIRMATION_REQUIRED},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, b, _ := txServer(t)
			s.verifyWait = tc.wait
			b.daemons = tc.daemons
			request := switchConfigRequest([2]string{tc.kind, "a"})
			owner := request.GetEntries()[0].GetNetwork().GetOwnerId()
			b.applied[owner] = tc.before
			b.runtime = map[string]func() (bool, *swtypes.Status){owner: tc.runtime}
			start := time.Now()
			out, err := s.ApplySwitchConfig(onConnection(t.Context(), "c1"), request)
			if err != nil || out.GetStatus().GetCode() != tc.want || !strings.Contains(out.GetStatus().GetMessage(), tc.message) {
				t.Fatalf("%v %v", out.GetStatus(), err)
			}
			if time.Since(start) > 20*time.Second {
				t.Fatal("waited for something that cannot recover")
			}
			if tc.want != swerrors.CONFIRMATION_REQUIRED {
				if b.applied[owner] != tc.before {
					t.Fatal("not rolled back")
				}
				return
			}
			out, err = s.ApplySwitchConfig(onConnection(t.Context(), "c2"), request)
			if err != nil || out.GetStatus().GetCode() != 0 {
				t.Fatalf("confirm: %v %v", out.GetStatus(), err)
			}
		})
	}
}

// A daemon that dies while the generation waits for confirmation is found by
// the check at confirmation.
func TestSwitchConfigConfirmationVerifiesDaemons(t *testing.T) {
	s, b, _ := txServer(t)
	request := switchConfigRequest([2]string{"VRF", "a"})
	if out, err := s.ApplySwitchConfig(onConnection(t.Context(), "c1"), request); err != nil || out.GetStatus().GetCode() != swerrors.CONFIRMATION_REQUIRED {
		t.Fatalf("%v %v", out.GetStatus(), err)
	}
	b.daemons = func() (map[string]string, error) { return map[string]string{"swss.service": "1"}, nil }
	out, err := s.ApplySwitchConfig(onConnection(t.Context(), "c2"), request)
	if err != nil || out.GetStatus().GetCode() != swerrors.ROLLED_BACK || !strings.Contains(out.GetStatus().GetMessage(), "bgp.service stopped running") {
		t.Fatalf("%v %v", out.GetStatus(), err)
	}
}
