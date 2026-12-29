// SPDX-License-Identifier: Apache-2.0
package artifact

import (
	"encoding/json"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"
)

// The three constants below, and testdata/switchlet-journals.jsonl, were
// recorded when the agent was renamed to switchlet, which changed the names in
// all of them. The hash of the unit was recorded again when the flags of the VLAN
// and breakout journals were removed, before any release had the new names.
// They must not change:
//   - an installed unit is recognised by its exact bytes;
//   - a generation whose identity changes is refused, and its switchlet would
//     be restarted;
//   - after a rollback of the supervisor the older one reads the journal, and it
//     refuses fields it does not know.
const (
	recordedUnitSHA256 = "903e70b5fb3d2c20369f086088e95565c5a908d73d9c5b9975f4049cf0713fc8"
	recordedBundle     = `{"provisioned":true,"owner":"artifact-uid","target":"leaf-01","generation":7,"baseline":"switchlet-ztp","files":[{"slot":"SwitchletBinary","sha256":"911921efb65c921a46ce5ca47d375851ef9647663c7facf289e426e5cf288264"}],"unit":{"hostGuard":true,"bindAddress":"","port":0,"switchConfigTransactions":true,"switchConfigOwnership":true,"sonicContainerAccess":true,"writeCeiling":["base","network"],"switchlet":{"serialNumber":"ABC123"}}}`
	recordedIdentity   = "81e0d8e3ef7943c750de52572864a4c594ec1e295bb6d3e9388362aef4bf05b9"
	recordedJournals   = "testdata/switchlet-journals.jsonl"
)

func recordedRelease() Bundle {
	data := []byte("switchlet")
	return Bundle{Provisioned: true, Owner: "artifact-uid", Target: "leaf-01", Generation: 7, Baseline: SwitchletBaseline,
		Unit: switchletOptions("ABC123"), Files: []File{{Slot: "SwitchletBinary", SHA256: Digest(data), Data: data}}}
}

func TestSwitchletReleaseKeepsItsIdentity(t *testing.T) {
	b := recordedRelease()
	unit, err := SwitchletUnit(*b.Unit)
	if err != nil || Digest(unit) != recordedUnitSHA256 {
		t.Errorf("unit %s changed (%v):\n%s", Digest(unit), err, unit)
	}
	if raw, err := json.Marshal(b.WithoutContent()); err != nil || string(raw) != recordedBundle {
		t.Errorf("hashed bundle changed (%v):\n%s", err, raw)
	}
	if b.Identity() != recordedIdentity {
		t.Errorf("identity changed: %s", b.Identity())
	}
}

// volatile are the fields of a journal that differ between two runs.
var volatile = regexp.MustCompile(`"(token|deadline)":"[^"]*"`)

// journalLifecycle takes a switch through a confirmed release, a reboot and a
// release that is rolled back, and returns the journal after every step.
func journalLifecycle(t *testing.T) []string {
	t.Helper()
	p := newProvisionedSwitch(t)
	var journals []string
	record := func() {
		t.Helper()
		raw, err := os.ReadFile(p.root + "/host/artifacts/journal.json")
		if err != nil {
			t.Fatal(err)
		}
		journals = append(journals, volatile.ReplaceAllStringFunc(string(raw), func(s string) string {
			if strings.HasPrefix(s, `"token"`) {
				return `"token":"` + strings.Repeat("0", 32) + `"`
			}
			return `"deadline":"2026-12-28T00:00:00Z"`
		}))
	}
	step := func(do func()) { t.Helper(); do(); record() }
	request := func(name string) {
		t.Helper()
		data := release(p.fakeSwitch, name)
		p.store(data)
		if _, err := p.request(data); err != nil {
			t.Fatal(err)
		}
	}
	prove := func() {
		t.Helper()
		if _, err := p.report(p.pid, true); err != nil {
			t.Fatal(err)
		}
	}
	step(func() { request("v2") })
	step(func() { p.tick(1) })
	step(func() { p.tick(1) })
	step(prove)
	step(func() {
		p.reboot()
		p.e.BootRuntimeRestore = func() error { return nil }
		if err := p.e.RestoreBoot(); err != nil {
			t.Fatal(err)
		}
	})
	step(func() { p.restart(); p.tick(1) })
	p.gen = 2
	step(func() { request("v3") })
	step(func() { p.tick(2) })
	step(func() {
		p.uptime += 6 * time.Minute
		activate := p.e.Activate
		p.e.Activate = func() error { return os.ErrInvalid }
		if err := p.e.Tick(time.Now()); err == nil {
			t.Fatal("the rollback was not interrupted")
		}
		p.e.Activate = activate
	})
	step(func() { p.tick(1) })
	step(prove)
	return journals
}

func TestSwitchletJournalKeepsItsFormat(t *testing.T) {
	got := journalLifecycle(t)
	raw, err := os.ReadFile(recordedJournals)
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(got) != len(want) {
		t.Fatalf("%d journals, recorded %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("journal %d:\n%s\nrecorded:\n%s", i, got[i], want[i])
		}
	}
}

// Every journal an earlier supervisor left is read, and written back unchanged.
func TestRecordedSwitchletJournalsAreRead(t *testing.T) {
	raw, err := os.ReadFile(recordedJournals)
	if err != nil {
		t.Fatal(err)
	}
	p := newProvisionedSwitch(t)
	for line := range strings.Lines(string(raw)) {
		line = strings.TrimSpace(line)
		p.write("host/artifacts/journal.json", []byte(line), 0600)
		j, err := p.e.load()
		if err != nil {
			t.Fatalf("%v: %s", err, line)
		}
		if again, err := json.Marshal(j); err != nil || string(again) != line {
			t.Errorf("rewritten as (%v)\n%s\nread:\n%s", err, again, line)
		}
	}
}

// The listener fields are only there for the identity: a release that sets
// them is refused, not taken for one without a listener.
func TestReleaseWithAListenerIsRefused(t *testing.T) {
	for name, set := range map[string]func(*UnitOptions){
		"bindAddress": func(o *UnitOptions) { o.BindAddress = "127.0.0.1" },
		"port":        func(o *UnitOptions) { o.Port = 50051 },
	} {
		b := recordedRelease()
		if err := b.Validate(); err != nil {
			t.Fatal(err)
		}
		options := *b.Unit
		set(&options)
		b.Unit = &options
		if err := b.Validate(); err == nil || !strings.Contains(err.Error(), "no listener") {
			t.Errorf("%s: %v", name, err)
		}
	}
}
