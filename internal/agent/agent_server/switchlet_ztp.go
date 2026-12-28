// SPDX-License-Identifier: Apache-2.0

package agent_server

import (
	"context"
	"os"
	"time"
)

const (
	// ztpDHCPPolicyFile exists from the start of SONiC's ZTP until ZTP has
	// restored the network configuration at its end. An agent in a container
	// may not see it.
	ztpDHCPPolicyFile = "/etc/network/ifupdown2/policy.d/ztp_dhcp.json"
	ztpPollInterval   = 5 * time.Second
	// ztpSettleTimeout bounds the wait once ZTP is not active any more, for
	// a marker that never appears or a file that ZTP left behind.
	ztpSettleTimeout = 2 * time.Minute
	ztpLogInterval   = 5 * time.Minute
)

// ztpStateBackend reads whether SONiC's ZTP is active and CONFIG_DB loaded.
type ztpStateBackend interface {
	ZTPState(ctx context.Context) (active, loaded bool, err error)
}

// ztpGate holds the switchlet back while SONiC's own ZTP runs the switch.
// The generated script starts the switchlet before ZTP is finished: ZTP then
// removes its settings from CONFIG_DB, restarts the management interface and
// may reload the whole saved configuration. A generation applied meanwhile
// could lose its management path or its rows, or save ZTP's settings. While
// ZTP is active the switchlet also does not redeem its join token, so that a
// first boot that starts over is not an enrollment conflict.
type ztpGate struct {
	backend    ztpStateBackend
	policyFile string
	poll       time.Duration
	settle     time.Duration
	logf       func(string, ...any)
}

func newZTPGate(backend ztpStateBackend, logf func(string, ...any)) ztpGate {
	return ztpGate{backend: backend, policyFile: ztpDHCPPolicyFile, poll: ztpPollInterval, settle: ztpSettleTimeout, logf: logf}
}

// wait returns once ZTP has finished. It waits without limit while ZTP is
// active, and at most settle after that.
func (g ztpGate) wait(ctx context.Context) error {
	inactiveSince, logged := time.Now(), time.Time{}
	for {
		active, loaded, err := g.backend.ZTPState(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var why string
		switch {
		case err != nil:
			why = "the state of ZTP cannot be read: " + err.Error()
		case active:
			why = "SONiC's ZTP is active"
		case !loaded:
			why = "CONFIG_DB is not loaded yet"
		default:
			if _, err := os.Lstat(g.policyFile); err != nil {
				if !logged.IsZero() {
					g.logf("switchlet: SONiC's ZTP has finished; starting")
				}
				return nil
			}
			why = "SONiC's ZTP is finishing (" + g.policyFile + " exists)"
		}
		now := time.Now()
		if err == nil && active {
			inactiveSince = now
		} else if now.Sub(inactiveSince) >= g.settle {
			g.logf("switchlet: %s, for %s; starting anyway", why, g.settle)
			return nil
		}
		if logged.IsZero() || now.Sub(logged) >= ztpLogInterval {
			logged = now
			g.logf("switchlet: not enrolling and not applying configuration yet: %s", why)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(g.poll):
		}
	}
}
