// SPDX-License-Identifier: Apache-2.0

package nativeprog

import (
	"context"
	"fmt"
	"io"
	"strings"
)

// parseTimedatectl answers `timedatectl set-timezone ZONE`: a call of
// systemd-timedated without interactive authorization, as timedatectl makes it
// for root.
func parseTimedatectl(args []string) (runFunc, bool) {
	if len(args) != 2 || args[0] != "set-timezone" || args[1] == "" || strings.HasPrefix(args[1], "-") {
		return nil, false
	}
	return func(ctx context.Context, env Env, _ io.Writer) error {
		return withBus(ctx, env, func(conn Bus) error {
			if err := conn.Object("org.freedesktop.timedate1", "/org/freedesktop/timedate1").CallWithContext(ctx, "org.freedesktop.timedate1.SetTimezone", 0, args[1], false).Err; err != nil {
				return fmt.Errorf("timedated set-timezone: %w", err)
			}
			return nil
		})
	}, true
}
