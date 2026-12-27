// SPDX-License-Identifier: Apache-2.0

package agent_server

import (
	"context"
	"time"

	"github.com/kubermatic-labs/sonic-operator/internal/artifact"
)

// switchletProver is the running switchlet's part of its own upgrade. The
// supervisor decides; see internal/artifact/switchlet_upgrade.go.
type switchletProver struct {
	// Prove is switchlet.Switchlet.Prove.
	Prove func(context.Context) error
	// Report asks and tells the artifact supervisor of this switch.
	Report func(context.Context, artifact.SwitchletReport) (*artifact.SwitchletUpgrade, error)
	// Interval is the wait between two attempts. Default 2s.
	Interval time.Duration
	Logf     func(string, ...any)
}

// run reports until the supervisor expects nothing more from this process or
// ctx ends. An upgrade restarts the switchlet, so each process reports once.
func (p switchletProver) run(ctx context.Context) {
	if p.Interval <= 0 {
		p.Interval = 2 * time.Second
	}
	last := ""
	// note logs a line when it changes, not on every attempt.
	note := func(line string) {
		if line != last {
			p.Logf("switchlet upgrade: %s", line)
			last = line
		}
	}
	reached := false
	for {
		u, err := p.Report(ctx, artifact.SwitchletReport{Protocol: artifact.SwitchletProofProtocol, Reached: reached})
		reached = false
		switch {
		case ctx.Err() != nil:
			return
		case err != nil:
			note("the artifact supervisor did not accept the report, trying again: " + err.Error())
		case u.Settled:
			p.settled(u)
			return
		case u.Wanted:
			if err := p.Prove(ctx); err != nil {
				note("not proven yet, trying again: " + err.Error())
				break
			}
			reached = true
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(p.Interval):
		}
	}
}

func (p switchletProver) settled(u *artifact.SwitchletUpgrade) {
	switch u.Phase {
	case "":
	case "Confirmed":
		p.Logf("switchlet upgrade: this version is confirmed (attempt %d)", u.Attempt)
	default:
		p.Logf("switchlet upgrade: the last new version was not kept (%s, %s, attempt %d); this is the version that was restored", u.Phase, u.Reason, u.Attempt)
	}
}
