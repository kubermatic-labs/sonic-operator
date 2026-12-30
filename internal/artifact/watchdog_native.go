// SPDX-License-Identifier: Apache-2.0
package artifact

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/host"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn"
)

// watchdogRehearsalTime is longer than the 40 seconds after which the watchdog
// ends by itself.
const watchdogRehearsalTime = 45 * time.Second

var (
	watchdogService = path.Base(host.RecoveryServiceFile)
	watchdogTimer   = path.Base(host.RecoveryTimerFile)
)

// properties reads properties of a unit.
func (n *Native) properties(ctx context.Context, unit string, names ...string) (map[string]string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := n.command(ctx, "/usr/bin/systemctl", "show", "--property="+strings.Join(names, ","), unit)
	if err != nil {
		return nil, err
	}
	values := map[string]string{}
	for line := range strings.Lines(string(out)) {
		if name, value, ok := strings.Cut(strings.TrimSuffix(line, "\n"), "="); ok {
			values[name] = value
		}
	}
	for _, name := range names {
		if _, ok := values[name]; !ok {
			return nil, fmt.Errorf("systemd does not report %s of %s", name, unit)
		}
	}
	return values, nil
}

// CheckUnits implements WatchdogHost.
func (n *Native) CheckUnits(ctx context.Context) error {
	for file, want := range map[string][]byte{host.RecoveryServiceFile: host.RecoveryServiceUnit(), host.RecoveryTimerFile: host.RecoveryTimerUnit()} {
		unit := path.Base(file)
		if data, mode, err := n.Engine.read(strings.TrimPrefix(file, "/")); err != nil || mode != 0644 || !bytes.Equal(data, want) {
			return fmt.Errorf("%s is not the one of this release; run ZTP again", unit)
		}
		p, err := n.properties(ctx, unit, "FragmentPath", "DropInPaths", "NeedDaemonReload")
		if err != nil {
			return err
		}
		if p["FragmentPath"] != file || p["DropInPaths"] != "" || p["NeedDaemonReload"] != "no" {
			return fmt.Errorf("systemd runs %s with other settings than its file, for example a drop-in; remove them and run systemctl daemon-reload", unit)
		}
	}
	cfg, mode, err := n.Engine.read(strings.TrimPrefix(host.RecoveryConfigFile, "/"))
	if layout, ok := host.FleetLayoutOfConfigSHA256(Digest(cfg)); err != nil || mode != 0600 || !ok || layout != host.FleetLayoutV2 {
		return fmt.Errorf("the configuration of the rollback watchdog is not the one that ZTP installs; run ZTP again")
	}
	p, err := n.properties(ctx, watchdogTimer, "ActiveState", "UnitFileState")
	if err != nil {
		return err
	}
	if p["ActiveState"] != "active" || p["UnitFileState"] != "enabled" {
		return fmt.Errorf("%s is not enabled and active; run systemctl enable --now %s", watchdogTimer, watchdogTimer)
	}
	return nil
}

// LastPass implements WatchdogHost.
func (n *Native) LastPass(ctx context.Context) (WatchdogPass, error) {
	p, err := n.properties(ctx, watchdogService, "ActiveState", "Result", "ExecMainStatus", "ExecMainStartTimestampMonotonic", "ExecMainExitTimestampMonotonic")
	if err != nil {
		return WatchdogPass{}, err
	}
	started, err := strconv.ParseInt(p["ExecMainStartTimestampMonotonic"], 10, 64)
	if err != nil {
		return WatchdogPass{}, fmt.Errorf("the start of the last watchdog pass is unknown")
	}
	exited, err := strconv.ParseInt(p["ExecMainExitTimestampMonotonic"], 10, 64)
	if err != nil {
		return WatchdogPass{}, fmt.Errorf("the end of the last watchdog pass is unknown")
	}
	resting := p["ActiveState"] == "inactive" || p["ActiveState"] == "failed"
	return WatchdogPass{Started: started, Finished: resting && started > 0 && exited >= started, Good: p["Result"] == "success" && p["ExecMainStatus"] == "0"}, nil
}

// Monotonic implements WatchdogHost.
func (n *Native) Monotonic() (int64, error) {
	var t unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_MONOTONIC, &t); err != nil {
		return 0, fmt.Errorf("monotonic clock unavailable")
	}
	return t.Nano() / 1000, nil
}

// Rehearse implements WatchdogHost.
func (n *Native) Rehearse(ctx context.Context, program, dir string) error {
	ctx, cancel := context.WithTimeout(ctx, watchdogRehearsalTime)
	defer cancel()
	var out []byte
	var err error
	for {
		cmd := exec.CommandContext(ctx, program, "--rehearse="+dir)
		cmd.Env = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin"}
		cmd.WaitDelay = time.Second
		// Busy: another command of this process was started while the file was
		// written, and has not closed it yet. That is no failed rehearsal.
		if out, err = cmd.CombinedOutput(); !errors.Is(err, unix.ETXTBSY) || txn.Backoff(ctx, 50*time.Millisecond) != nil {
			break
		}
	}
	if ctx.Err() != nil {
		return fmt.Errorf("the rehearsal did not end within %s", watchdogRehearsalTime)
	}
	if err != nil {
		lines := strings.Split(strings.TrimSpace(string(out)), "\n")
		// The caller filters it (SafeText).
		if last := strings.TrimSpace(lines[len(lines)-1]); last != "" && len(last) <= MaxReasonBytes {
			return fmt.Errorf("%s", last)
		}
		return fmt.Errorf("the rehearsal failed")
	}
	return nil
}
