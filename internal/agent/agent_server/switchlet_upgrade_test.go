// SPDX-License-Identifier: Apache-2.0

package agent_server

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/kubermatic-labs/sonic-operator/internal/artifact"
)

// The switchlet reports that it reached kube-apiserver only after it did, and
// only when the supervisor asks; it keeps trying through an outage and through
// refused reports, and stops once the upgrade is settled.
func TestSwitchletProver(t *testing.T) {
	outage := 3
	var proofs int
	var claims []bool
	phase := "Activating"
	refuse := true
	var logs []string
	p := switchletProver{
		Interval: time.Millisecond,
		Logf:     func(f string, a ...any) { logs = append(logs, fmt.Sprintf(f, a...)) },
		Prove: func(context.Context) error {
			proofs++
			if proofs <= outage {
				return errors.New("kube-apiserver is not reachable")
			}
			return nil
		},
		Report: func(_ context.Context, r artifact.SwitchletReport) (*artifact.SwitchletUpgrade, error) {
			claims = append(claims, r.Reached)
			switch {
			case r.Protocol != artifact.SwitchletProofProtocol:
				t.Error("wrong protocol")
			case r.Reached && phase != "AwaitingConfirmation":
				t.Error("claimed without being asked")
			case r.Reached && refuse:
				refuse = false
				return nil, errors.New("foreign recovery pending")
			case r.Reached:
				return &artifact.SwitchletUpgrade{Phase: "Confirmed", Attempt: 1, Settled: true}, nil
			case phase == "Activating":
				phase = "AwaitingConfirmation"
				return &artifact.SwitchletUpgrade{Phase: "Activating"}, nil
			}
			return &artifact.SwitchletUpgrade{Phase: phase, Wanted: true}, nil
		},
	}
	p.run(t.Context())
	// Three failed proofs, one that the supervisor could not take, and a
	// fresh one: a refused report is not repeated from memory.
	if proofs != 5 {
		t.Fatalf("%d proofs", proofs)
	}
	if !claims[len(claims)-1] {
		t.Fatalf("not reported: %v", claims)
	}
	if all := strings.Join(logs, "\n"); strings.Count(all, "not reachable") != 1 || !strings.Contains(all, "this version is confirmed") {
		t.Fatalf("logs:\n%s", all)
	}
}

// The version that was restored says so in its log.
func TestSwitchletProverReportsAFailedUpgrade(t *testing.T) {
	var logs []string
	p := switchletProver{
		Logf: func(f string, a ...any) { logs = append(logs, fmt.Sprintf(f, a...)) },
		Report: func(context.Context, artifact.SwitchletReport) (*artifact.SwitchletUpgrade, error) {
			return &artifact.SwitchletUpgrade{Phase: "RolledBack", Reason: "HealthUnverified", Attempt: 1, Settled: true}, nil
		},
	}
	p.run(t.Context())
	if len(logs) != 1 || !strings.Contains(logs[0], "RolledBack, HealthUnverified") {
		t.Fatalf("%v", logs)
	}
}

// A switchlet that ZTP or a container started has no supervisor to report to.
func TestOnlyTheSupervisedSwitchletReports(t *testing.T) {
	if switchletOptionsFromFlags().Upgrade != nil {
		t.Fatal("reports without --artifact-reservation-v1")
	}
	*artifactReservationV1 = true
	defer func() { *artifactReservationV1 = false }()
	if switchletOptionsFromFlags().Upgrade == nil {
		t.Fatal("the generated unit's switchlet does not report")
	}
}
