// SPDX-License-Identifier: Apache-2.0
package artifact

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

type Native struct {
	Engine *Engine
	Run    func(context.Context, string, ...string) ([]byte, error)

	// recordLockHeld is host.RecordLockHeld, except in tests.
	recordLockHeld func(dir string) bool
}

func nativeCommandContext(ctx context.Context, name string, args ...string) ([]byte, error) {
	// Command output is never returned as an error or logged: a consumer could
	// print credentials or artifact bytes on startup failure.
	out, err := exec.CommandContext(ctx, name, args...).Output()
	if err != nil {
		return nil, fmt.Errorf("native artifact lifecycle check failed")
	}
	return out, nil
}
func (n *Native) command(ctx context.Context, name string, args ...string) ([]byte, error) {
	ctx, release := n.Engine.boundContext(ctx)
	defer release()
	if n.Run != nil {
		return n.Run(ctx, name, args...)
	}
	return nativeCommandContext(ctx, name, args...)
}
func (n *Native) activationContext(j *journal) (context.Context, context.CancelFunc) {
	budget := 90 * time.Second
	if j.Phase != "RollingBack" && j.Phase != "RecoveringBoot" && !j.Deadline.IsZero() {
		remaining := time.Until(j.Deadline)
		if n.Engine.Uptime != nil {
			remaining = time.Duration(j.DeadlineUptime) - n.Engine.Uptime()
		}
		if remaining < budget {
			budget = remaining
		}
	}
	return context.WithTimeout(context.Background(), budget)
}
func (n *Native) Baseline() error {
	b, _, err := n.Engine.read("etc/sonic/sonic_version.yml")
	if err != nil || !shaPattern.MatchString(n.Engine.Policy.ImageSHA256) || Digest(b) != n.Engine.Policy.ImageSHA256 {
		return fmt.Errorf("installed SONiC image differs from approved baseline")
	}
	return nil
}
func (n *Native) Preflight(Bundle) error {
	if err := n.Engine.verifyProvisioned(); err != nil {
		return err
	}
	if err := n.Baseline(); err != nil {
		return err
	}
	// Only a unit the supervisor generated can be restored. Its exact bytes also
	// mean that no journal of the installed switchlet is dropped or moved.
	unit, _, err := n.Engine.read(switchletUnitPath)
	if err != nil {
		return fmt.Errorf("installed switchlet unit unreadable")
	}
	_, err = releaseSwitchletOptions(unit)
	return err
}

func (n *Native) Finalize() error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, err := n.command(ctx, "/usr/bin/systemctl", "daemon-reload")
	return err
}
func (n *Native) PID() string {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	out, err := n.command(ctx, "/usr/bin/systemctl", "show", "--property=MainPID", "--value", "sonic-operator-switchlet.service")
	if err != nil {
		return ""
	}
	pid := strings.TrimSpace(string(out))
	value, err := strconv.Atoi(pid)
	if err != nil || value < 1 {
		return ""
	}
	return pid
}
func (n *Native) BootID() string {
	b, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}
func (n *Native) Uptime() time.Duration {
	raw, err := os.ReadFile("/proc/uptime")
	if err != nil {
		return -1
	}
	fields := strings.Fields(string(raw))
	if len(fields) < 1 {
		return -1
	}
	seconds, err := strconv.ParseFloat(fields[0], 64)
	if err != nil || seconds < 0 {
		return -1
	}
	return time.Duration(seconds * float64(time.Second))
}
func (n *Native) Health() error {
	return n.health(false)
}
func (n *Native) SwitchletRecoveryHealth() error { return n.health(true) }

//nolint:gocyclo // Existing safety-check sequence; split only with dedicated tests.
func (n *Native) health(switchletOnly bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	command := func(name string, args ...string) ([]byte, error) { return n.command(ctx, name, args...) }
	if err := n.Baseline(); err != nil {
		return err
	}
	e := n.Engine
	j, err := e.load()
	if err != nil || j == nil {
		return fmt.Errorf("artifact journal unavailable")
	}
	if (j.Phase == "ActivatingBoot" || j.Phase == "RecoveringBoot") && j.Active != nil {
		copy := *j
		copy.Files = j.Active.Files
		copy.PreviousPID = ""
		copy.Phase = "Confirmed"
		j = &copy
	}
	if switchletOnly {
		copy := *j
		copy.Phase = "RollingBack"
		if j.BootPriorPhase != "" && j.Active != nil {
			copy.Files = append([]savedFile(nil), j.Active.Files...)
			for i := range copy.Files {
				copy.Files[i].Existed = true
				copy.Files[i].PreviousHash = copy.Files[i].Hash
				copy.Files[i].PreviousMode = copy.Files[i].Mode
			}
		}
		j = &copy
	}
	if err := e.verifyProvisioned(); err != nil {
		return err
	}
	for _, service := range []string{"sonic-operator-switchlet.service", "sonic-operator-artifact-supervisor.service"} {
		if _, err := command("/usr/bin/systemctl", "is-enabled", "--quiet", service); err != nil {
			return err
		}
	}
	pid := n.PID()
	if pid == "" || (switchletMutation(j) && j.Phase != "RollingBack" && j.PreviousPID != "" && pid == j.PreviousPID) {
		return fmt.Errorf("restarted switchlet process not verified")
	}
	if switchletMutation(j) && j.Phase == "RollingBack" && j.RollbackPID != "" && pid == j.RollbackPID {
		return fmt.Errorf("recovered switchlet process has not restarted")
	}
	// /proc/PID/exe is a kernel magic symlink, read only here with a validated PID.
	running, err := os.Open("/proc/" + pid + "/exe")
	if err != nil {
		return fmt.Errorf("running switchlet executable unavailable")
	}
	data, err := io.ReadAll(io.LimitReader(running, MaxBundleBytes+1))
	_ = running.Close()
	if err != nil || len(data) > MaxBundleBytes {
		return fmt.Errorf("running switchlet executable unreadable")
	}
	installed, _, err := e.read(switchletBinaryPath)
	if err != nil || Digest(data) != Digest(installed) {
		return fmt.Errorf("running and installed switchlet executables differ")
	}
	if err := validateRelease(e.accepted(j), Digest(data)); err != nil {
		return err
	}
	for _, f := range j.Files {
		if j.Phase == "RollingBack" {
			if !f.Existed {
				continue
			}
		}
		if f.Slot == slotUnit {
			unit, _, err := e.read(f.Path)
			if err != nil {
				return err
			}
			var expected string
			for _, line := range strings.Split(string(unit), "\n") {
				if strings.HasPrefix(line, "ExecStart=") {
					expected = strings.TrimPrefix(line, "ExecStart=")
				}
			}
			commandLine, err := os.ReadFile("/proc/" + pid + "/cmdline")
			if err != nil || expected == "" || strings.Join(strings.Split(strings.TrimRight(string(commandLine), "\x00"), "\x00"), " ") != expected {
				return fmt.Errorf("active switchlet options differ from declared unit")
			}
		}
	}
	return nil
}

// RestoreBootRuntime ends the restoration of the confirmed switchlet after a
// boot once that switchlet runs.
func (n *Native) RestoreBootRuntime() error {
	j, err := n.Engine.load()
	if err != nil || j == nil || j.Active == nil {
		return err
	}
	return n.Engine.Health()
}
func (n *Native) ActivateSwitchletRecovery() error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := n.command(ctx, "/usr/bin/systemctl", "daemon-reload"); err != nil {
		return err
	}
	_, err := n.command(ctx, "/usr/bin/systemctl", "--no-block", "restart", "sonic-operator-switchlet.service")
	return err
}
func (n *Native) Activate() error {
	e := n.Engine
	j, err := e.load()
	if err != nil || j == nil {
		return fmt.Errorf("activation journal unavailable")
	}
	ctx, cancel := n.activationContext(j)
	defer cancel()
	if _, err := n.command(ctx, "/usr/bin/systemctl", "daemon-reload"); err != nil {
		return err
	}
	if _, err := n.command(ctx, "/usr/bin/systemctl", "enable", "sonic-operator-switchlet.service"); err != nil {
		return err
	}
	// Nonblocking is essential during ordered boot: the switchlet is After this
	// supervisor, whose readiness must not wait on the switchlet startup job.
	if !switchletMutation(j) {
		return nil
	}
	_, err = n.command(ctx, "/usr/bin/systemctl", "--no-block", "restart", "sonic-operator-switchlet.service")
	return err
}
