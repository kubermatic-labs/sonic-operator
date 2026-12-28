// SPDX-License-Identifier: Apache-2.0
package artifact

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// provisionedSwitch is a fakeSwitch as ZTP installs it: no SwitchArtifact
// owns the supervisor, and the policy names the installed switchlet only.
type provisionedSwitch struct {
	*fakeSwitch
	uid string
	gen int64
}

func release(f *fakeSwitch, name string) []byte {
	elf := bytes.TrimSuffix(f.oldBin, []byte("old "+SwitchletProofProtocol))
	return append(bytes.Clone(elf), []byte(name+" "+SwitchletProofProtocol+" "+SwitchletUpgradeProtocol)...)
}

func newProvisionedSwitch(t *testing.T) *provisionedSwitch {
	t.Helper()
	f := newFakeSwitch(t)
	f.b.Files[0].Data = release(f, "v2")
	p := &provisionedSwitch{fakeSwitch: f, uid: "artifact-1", gen: 1}
	f.write(supervisorPath, []byte("supervisor"), 0755)
	f.write(supervisorUnitPath, []byte(SupervisorUnit), 0644)
	f.write(bootstrapPolicyPath, []byte("{}"), 0600)
	policy := Policy{Baseline: SwitchletBaseline, SwitchletUpgrades: &SwitchletUpgradePolicy{Releases: SwitchletReleasesDeclared, Accepted: []string{Digest(f.oldBin)}}}
	f.e.Close()
	e, err := Open(f.root, "/host/artifacts", policy, func() error { return nil }, func() error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.Close)
	f.attach(e)
	return p
}

func (p *provisionedSwitch) store(data []byte) {
	p.t.Helper()
	if err := StoreContent(p.t.Context(), p.root, Digest(data), func(_ context.Context, w io.Writer) error { _, err := w.Write(data); return err }); err != nil {
		p.t.Fatal(err)
	}
}

func (p *provisionedSwitch) request(data []byte) (*SwitchletState, error) {
	p.e.Preflight = func(Bundle) error { return p.e.verifyProvisioned() }
	return p.e.SwitchletRequest(p.t.Context(), fmt.Sprint(p.pid), SwitchletRequest{Protocol: SwitchletUpgradeProtocol, Owner: p.uid, Target: "leaf1", Generation: p.gen, SHA256: Digest(data)}, time.Now())
}

func (p *provisionedSwitch) state() *SwitchletState {
	p.t.Helper()
	s, err := p.e.SwitchletRequest(p.t.Context(), fmt.Sprint(p.pid), SwitchletRequest{Protocol: SwitchletUpgradeProtocol}, time.Now())
	if err != nil {
		p.t.Fatal(err)
	}
	return s
}

func (p *provisionedSwitch) upgrade(data []byte) {
	p.t.Helper()
	p.store(data)
	if s, err := p.request(data); err != nil || s.Phase != "Staged" || s.Settled {
		p.t.Fatalf("request: %+v %v", s, err)
	}
	p.tick(2)
	if u, err := p.report(p.pid, true); err != nil || u.Phase != "Confirmed" {
		p.t.Fatalf("not confirmed: %+v %v", u, err)
	}
}

// A switch that ZTP installed takes one release after the other, also from a
// new SwitchArtifact, across restarts of the supervisor and a reboot.
func TestProvisionedSwitchTakesDeclaredReleases(t *testing.T) {
	p := newProvisionedSwitch(t)
	if s := p.state(); !s.Enabled || !s.Settled || s.Phase != "" {
		t.Fatalf("%+v", s)
	}
	v2, v3 := release(p.fakeSwitch, "v2"), release(p.fakeSwitch, "v3")
	p.upgrade(v2)
	if s := p.state(); s.Owner != "artifact-1" || s.Generation != 1 || s.SHA256 != Digest(v2) || !s.Final {
		t.Fatalf("%+v", s)
	}
	p.reboot()
	if err := p.e.RestoreBoot(); err != nil {
		t.Fatal(err)
	}
	p.restart()
	p.gen = 2
	p.upgrade(v3)
	p.uid, p.gen = "artifact-2", 1
	p.upgrade(v2)
	if !bytes.Equal(p.installed(), v2) {
		t.Fatal("the last release is not installed")
	}
}

// A repeated or late request installs nothing twice and nothing old.
func TestSwitchletRequestReplay(t *testing.T) {
	p := newProvisionedSwitch(t)
	v2, v3 := release(p.fakeSwitch, "v2"), release(p.fakeSwitch, "v3")
	p.gen = 2
	p.upgrade(v2)
	restarts := p.restarts
	p.store(v2)
	if s, err := p.request(v2); err != nil || s.Phase != "Confirmed" {
		t.Fatalf("%+v %v", s, err)
	}
	p.store(v3)
	if _, err := p.request(v3); err == nil || !strings.Contains(err.Error(), "without a new generation") {
		t.Fatalf("other bytes under the same generation: %v", err)
	}
	p.gen = 1
	if _, err := p.request(v3); err == nil {
		t.Fatal("an older generation was accepted")
	}
	p.tick(3)
	if p.restarts != restarts || !bytes.Equal(p.installed(), v2) {
		t.Fatal("a replayed request changed the switch")
	}
	p.gen = 3
	if _, err := p.request(v3); err != nil {
		t.Fatal(err)
	}
	p.uid = "artifact-2"
	p.store(v2)
	if _, err := p.request(v2); err == nil || !strings.Contains(err.Error(), "in flight") {
		t.Fatalf("a release replaced one in flight: %v", err)
	}
}

// A release that does not stay up is rolled back to what ran before, and the
// switch takes the next generation.
func TestProvisionedSwitchRollsBackABadRelease(t *testing.T) {
	p := newProvisionedSwitch(t)
	bad, good := release(p.fakeSwitch, "v2"), release(p.fakeSwitch, "v3")
	p.b.Files[0].Data = bad
	p.crashing = true
	p.store(bad)
	if _, err := p.request(bad); err != nil {
		t.Fatal(err)
	}
	p.tick(2)
	p.reopen()
	p.timeout()
	p.wantOld()
	if s := p.state(); s.Phase != "RolledBack" || s.Reason != "HealthUnverified" || !s.Final || !s.Settled {
		t.Fatalf("%+v", s)
	}
	if _, err := p.request(bad); err == nil {
		t.Fatal("the condemned release was installed again")
	}
	p.gen++
	p.upgrade(good)
}

func TestSwitchletRequestRefusals(t *testing.T) {
	for name, tc := range map[string]struct {
		prepare func(*provisionedSwitch) []byte
		want    string
	}{
		"no policy": {func(p *provisionedSwitch) []byte {
			p.e.Policy.SwitchletUpgrades = nil
			return release(p.fakeSwitch, "v2")
		}, "not enabled"},
		"other policy": {func(p *provisionedSwitch) []byte {
			p.e.Policy.SwitchletUpgrades.Releases = "Anything"
			return release(p.fakeSwitch, "v2")
		}, "invalid switchlet upgrade policy"},
		"cannot upgrade itself": {func(p *provisionedSwitch) []byte { return append(bytes.Clone(p.oldBin), 'x') }, "cannot request upgrades"},
		"foreign unit": {func(p *provisionedSwitch) []byte {
			p.write(switchletUnitFile, []byte("[Service]\nExecStart=/usr/local/sbin/sonic-operator-switchlet --switchlet\n"), 0644)
			return release(p.fakeSwitch, "v2")
		}, "not the generated one"},
		"foreign binary": {func(p *provisionedSwitch) []byte {
			p.write("usr/local/sbin/sonic-operator-switchlet", append(bytes.Clone(p.oldBin), 'x'), 0755)
			return release(p.fakeSwitch, "v2")
		}, "neither installed by ZTP nor confirmed"},
		"SwitchArtifact bootstrap": {func(p *provisionedSwitch) []byte {
			if err := os.MkdirAll(filepath.Join(p.root, bootstrapState), 0700); err != nil {
				p.t.Fatal(err)
			}
			p.write(bootstrapState[1:]+"/owner.json", []byte("{}"), 0600)
			return release(p.fakeSwitch, "v2")
		}, "belongs to a SwitchArtifact bootstrap"},
		"changed supervisor unit": {func(p *provisionedSwitch) []byte {
			p.write(supervisorUnitPath, []byte("x"), 0644)
			return release(p.fakeSwitch, "v2")
		}, "supervisor unit"},
	} {
		t.Run(name, func(t *testing.T) {
			p := newProvisionedSwitch(t)
			data := tc.prepare(p)
			p.store(data)
			before := p.installed()
			_, err := p.request(data)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
			if SafeReason(err) != err.Error() {
				t.Errorf("the reason does not reach the switchlet: %q", SafeReason(err))
			}
			if j, err := p.e.load(); err != nil || j != nil || !bytes.Equal(before, p.installed()) {
				t.Fatalf("the refusal left a trace: %+v %v", j, err)
			}
		})
	}
	p := newProvisionedSwitch(t)
	if _, err := p.e.SwitchletRequest(t.Context(), "1", SwitchletRequest{Protocol: SwitchletUpgradeProtocol, Owner: "x"}, time.Now()); !errors.Is(err, errNotTheSwitchlet) {
		t.Fatalf("another process requested a release: %v", err)
	}
	if _, err := p.request(release(p.fakeSwitch, "v2")); err == nil || !strings.Contains(err.Error(), "content unavailable") {
		t.Fatalf("a release without content: %v", err)
	}
}

func TestStoreContentKeepsOnlyVerifiedBytes(t *testing.T) {
	_, root := testEngine(t)
	want := []byte("release")
	blobs := filepath.Join(root, ContentDir, "blobs")
	put := func(data []byte, failure error) error {
		return StoreContent(t.Context(), root, Digest(want), func(_ context.Context, w io.Writer) error {
			_, err := w.Write(data)
			return errors.Join(err, failure)
		})
	}
	if err := put([]byte("other"), nil); !errors.Is(err, ErrDigestMismatch) {
		t.Fatalf("other bytes stored: %v", err)
	}
	if err := put(want[:3], errors.New("connection lost")); err == nil {
		t.Fatal("a partial download was stored")
	}
	if left, _ := filepath.Glob(filepath.Join(root, ContentDir, "*", "*")); len(left) != 0 {
		t.Fatalf("left %v", left)
	}
	if err := put(want, nil); err != nil {
		t.Fatal(err)
	}
	if err := put(nil, errors.New("downloaded again")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(blobs, Digest(want)), []byte("damaged"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := put(want, nil); err != nil {
		t.Fatal(err)
	}
	if data, err := readContent(t.Context(), root, Digest(want)); err != nil || !bytes.Equal(data, want) {
		t.Fatalf("%q %v", data, err)
	}
}

// An upgrade keeps the commands of the installed unit, and so does the
// rollback of a release that does not prove itself.
func TestSwitchletUpgradeKeepsCommands(t *testing.T) {
	p := newProvisionedSwitch(t)
	options := switchletOptions("ABC123")
	options.Switchlet.Commands = true
	unit, err := SwitchletUnit(*options)
	if err != nil {
		t.Fatal(err)
	}
	p.write(switchletUnitFile, unit, 0644)
	keeps := func(when string) {
		t.Helper()
		if got, err := os.ReadFile(filepath.Join(p.root, switchletUnitFile)); err != nil || !bytes.Equal(got, unit) {
			t.Fatalf("%s: the unit changed (%v):\n%s", when, err, got)
		}
	}
	v2, v3 := release(p.fakeSwitch, "v2"), release(p.fakeSwitch, "v3")
	p.upgrade(v2)
	keeps("after the upgrade")
	p.gen = 2
	p.store(v3)
	if _, err := p.request(v3); err != nil {
		t.Fatal(err)
	}
	p.tick(2)
	if !bytes.Equal(p.installed(), v3) {
		t.Fatal("the release was not installed")
	}
	p.timeout()
	if !bytes.Equal(p.installed(), v2) {
		t.Fatal("the release was not rolled back")
	}
	keeps("after the rollback")
}
