// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"fmt"

	"github.com/godbus/dbus/v5"

	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/nativeprog"
)

// restartSystemdUnit restarts unit through systemd's D-Bus API and waits for
// the job to finish, as `systemctl restart` does. The switchlet image has no
// systemctl; the system bus is the one the switchlet already uses to save the
// configuration.
func restartSystemdUnit(ctx context.Context, unit string) error {
	conn, err := dbus.ConnectSystemBus(dbus.WithContext(ctx))
	if err != nil {
		return fmt.Errorf("system bus: %w", err)
	}
	defer func() { _ = conn.Close() }()
	return restartUnitOn(ctx, conn, unit)
}

type systemdBus = nativeprog.Bus

func restartUnitOn(ctx context.Context, conn systemdBus, unit string) error {
	return nativeprog.UnitJob(ctx, conn, "RestartUnit", unit)
}
