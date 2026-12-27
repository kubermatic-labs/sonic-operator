// SPDX-License-Identifier: Apache-2.0

package agent_server

import (
	"context"
)

// reachability returns the engine's check whether kube-apiserver answers
// after a rollback (txn.Options.Reachable), or nil outside switchlet mode,
// where a generation that is not confirmed in time is always latched.
func (c *switchletConfirmer) reachability() func(context.Context) error {
	if c == nil {
		return nil
	}
	return func(ctx context.Context) error {
		s, err := c.switchlet()
		if err != nil {
			return err
		}
		return s.Reachable(ctx)
	}
}
