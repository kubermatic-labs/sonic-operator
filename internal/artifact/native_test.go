// SPDX-License-Identifier: Apache-2.0
package artifact

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func nativeSwitch(t *testing.T) (*provisionedSwitch, *Native) {
	t.Helper()
	p := newProvisionedSwitch(t)
	image := []byte("image")
	if err := os.MkdirAll(filepath.Join(p.root, "etc/sonic"), 0700); err != nil {
		t.Fatal(err)
	}
	p.write("etc/sonic/sonic_version.yml", image, 0644)
	p.e.Policy.ImageSHA256 = Digest(image)
	return p, &Native{Engine: p.e}
}

func TestPreflight(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*provisionedSwitch)
		want   string
	}{
		"as installed": {func(*provisionedSwitch) {}, ""},
		"other image":  {func(p *provisionedSwitch) { p.write("etc/sonic/sonic_version.yml", []byte("other"), 0644) }, "SONiC image differs"},
		"no unit":      {func(p *provisionedSwitch) { _ = os.Remove(filepath.Join(p.root, switchletUnitFile)) }, "unreadable"},
		// Another journal path may hold a transaction in flight.
		"moved journal": {func(p *provisionedSwitch) {
			unit, _ := SwitchletUnit(*switchletOptions("ABC123"))
			p.write(switchletUnitFile, []byte(strings.Replace(string(unit), "--transaction-journal-dir=/host/", "--transaction-journal-dir=/var/", 1)), 0644)
		}, "not the generated one"},
		"foreign supervisor": {func(p *provisionedSwitch) { p.write(supervisorUnitPath, []byte("x"), 0644) }, "supervisor unit"},
	} {
		t.Run(name, func(t *testing.T) {
			p, n := nativeSwitch(t)
			tc.change(p)
			err := n.Preflight(Bundle{})
			if (tc.want == "") != (err == nil) || err != nil && !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
		})
	}
}

// Activation touches the switchlet service only.
func TestActivateRestartsTheSwitchletOnly(t *testing.T) {
	p, n := nativeSwitch(t)
	data := release(p.fakeSwitch, "v2")
	p.store(data)
	if _, err := p.request(data); err != nil {
		t.Fatal(err)
	}
	var calls []string
	n.Run = func(_ context.Context, name string, args ...string) ([]byte, error) {
		calls = append(calls, name+" "+strings.Join(args, " "))
		return nil, nil
	}
	if err := n.Activate(); err != nil {
		t.Fatal(err)
	}
	if want := []string{"/usr/bin/systemctl daemon-reload", "/usr/bin/systemctl enable sonic-operator-switchlet.service", "/usr/bin/systemctl --no-block restart sonic-operator-switchlet.service"}; !slices.Equal(calls, want) {
		t.Fatalf("%q", calls)
	}
}

// The restoration after a boot does not end before the confirmed switchlet runs.
func TestBootRestorationWaitsForTheSwitchlet(t *testing.T) {
	p, n := nativeSwitch(t)
	p.upgrade(release(p.fakeSwitch, "v2"))
	p.reboot()
	n.Engine = p.e
	p.e.BootRuntimeRestore = n.RestoreBootRuntime
	p.write("usr/local/sbin/sonic-operator-switchlet", p.oldBin, 0755) // reset by the image
	if err := p.e.RestoreBoot(); err != nil {
		t.Fatal(err)
	}
	if Digest(p.installed()) != Digest(release(p.fakeSwitch, "v2")) {
		t.Fatal("the confirmed switchlet was not restored")
	}
	if err := p.e.Tick(time.Now()); err == nil || p.journal().Phase != "ActivatingBoot" {
		t.Fatalf("ended without the switchlet: %v", err)
	}
	p.restart()
	p.tick(1)
	if j := p.journal(); j.Phase != "Confirmed" || j.Active.BootID != p.boot || j.Reserved {
		t.Fatalf("%+v", j)
	}
}

func TestNativeCommandsKeepTheRequestCancellation(t *testing.T) {
	e, _ := testEngine(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	e.mu.Lock()
	defer e.mu.Unlock()
	defer e.bindRequest(ctx)()
	calls := 0
	n := &Native{Engine: e, Run: func(ctx context.Context, _ string, _ ...string) ([]byte, error) {
		calls++
		return nil, ctx.Err()
	}}
	if err := n.Finalize(); err == nil || calls != 1 {
		t.Fatalf("canceled finalization: %v, %d calls", err, calls)
	}
}
