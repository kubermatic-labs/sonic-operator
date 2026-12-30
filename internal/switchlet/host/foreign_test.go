// SPDX-License-Identifier: Apache-2.0
package host

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn"
)

// settle makes the switch run and save the rows of db, as if they had been
// there before the operator.
func (f *systemFixture) settle(s SNMP) {
	f.t.Helper()
	f.files["/etc/sonic/config_db.json"], _ = json.Marshal(f.db)
	f.files["/etc/snmp/snmpd.conf"] = f.config(f.db)
	f.files[snmpBootstrapPath], _ = snmpBootstrap(s)
	f.loaded = cloneDB(f.db)
}

// applySystem applies q as generation number and confirms it.
func (s *systemTransaction) applySystem(t *testing.T, number int64, q Request) txn.Report {
	t.Helper()
	r, err := s.engine.Apply(t.Context(), s.plan(number, q), "c1")
	if err == nil && r.Outcome == txn.OutcomeAwaitingConfirmation {
		r, err = s.engine.Apply(t.Context(), s.plan(number, q), "c2")
	}
	if err != nil {
		t.Fatalf("%+v %v", r, err)
	}
	return r
}

// ownSystem makes the owner of q the owner of the parts q declares, as an
// earlier generation leaves it: a change by q is then no first claim.
func ownSystem(t *testing.T, e *Engine, q Request) {
	t.Helper()
	q.Revision = "0"
	if err := e.backend.(*Native).recordSystemClaim(nil, q); err != nil {
		t.Fatal(err)
	}
	if err := e.withRecord(t.Context(), func(r *record) error {
		r.System = requestClaim(q)
		return e.save(r)
	}); err != nil {
		t.Fatal(err)
	}
}

// adopt applies q, which changes no foreign setting.
func (s *systemTransaction) adopt(t *testing.T, number int64, q Request) {
	t.Helper()
	if r := s.applySystem(t, number, q); r.Outcome != txn.OutcomeApplied {
		t.Fatalf("not adopted: %+v", r)
	}
}

// The first claim of the SNMP settings never removes a community, a user, a
// location or a contact that is on the switch: it is refused, the refusal
// names the rows and the manual step, but no credential, and nothing changes.
func TestFirstClaimRefusesForeignSNMP(t *testing.T) {
	const first, second, third = "foreign-one", "foreign-two", "declared-three"
	ro := map[string]string{"TYPE": "RO"}
	for name, tc := range map[string]struct {
		change func(Database)
		snmp   SNMP
		names  []string
	}{
		"communities": {func(db Database) {
			db["SNMP_COMMUNITY"] = map[string]map[string]string{first: ro, second: ro}
		}, SNMP{Location: "public", Community: third}, []string{"SNMP_COMMUNITY (2 rows"}},
		"one of two communities": {func(db Database) {
			db["SNMP_COMMUNITY"] = map[string]map[string]string{first: ro, third: ro}
		}, SNMP{Location: "public", Community: third}, []string{"SNMP_COMMUNITY (1 row"}},
		"user": {func(db Database) {
			db["SNMP_USER"] = map[string]map[string]string{"foreign-user": snmpUserRow(fixtureUSMUser(SNMPAuthPriv))}
		}, SNMP{Location: "public"}, []string{"SNMP_USER (1 row"}},
		"location": {func(Database) {}, SNMP{Location: "rack-7"}, []string{"SNMP|LOCATION"}},
		"contact": {func(db Database) {
			db["SNMP"]["CONTACT"] = map[string]string{"foreign-contact": "x"}
		}, SNMP{Location: "public", Contact: "me you"}, []string{"SNMP|CONTACT"}},
	} {
		t.Run(name, func(t *testing.T) {
			s := newSystemTransaction(t)
			tc.change(s.f.db)
			s.f.settle(SNMP{Location: "public"})
			db, files := s.state()
			restarts := s.f.restarts
			r := s.applySystem(t, 1, s.f.request(tc.snmp))
			after, afterFiles := s.state()
			if !reflect.DeepEqual(db, after) || !reflect.DeepEqual(files, afterFiles) || s.f.restarts != restarts || s.saves != 0 {
				t.Errorf("the refused claim changed the switch:\n%v\n%v", db, after)
			}
			if r.Outcome != txn.OutcomeRolledBack {
				t.Fatalf("not refused: %+v", r)
			}
			for _, want := range append(tc.names, "ForeignConflict", "by hand", "new generation") {
				if !strings.Contains(r.Reason, want) {
					t.Errorf("%q does not contain %q", r.Reason, want)
				}
			}
			for _, secret := range []string{first, second, third, "foreign-user", "foreign-contact", string(fixtureUSMUser(SNMPAuthPriv).AuthPassword), string(fixtureUSMUser(SNMPAuthPriv).PrivPassword)} {
				if strings.Contains(r.Reason, secret) {
					t.Errorf("the refusal shows %q: %s", secret, r.Reason)
				}
			}
			if out, err := s.f.engine.Get(t.Context(), s.f.request(tc.snmp), ""); err != nil || out.Owner != "" {
				t.Errorf("the refused setting is claimed: %+v %v", out, err)
			}
		})
	}
}

// An NTP server and an NTP global input that are on the switch are refused
// and named; a server that is only in the request is added.
func TestFirstClaimRefusesForeignNTP(t *testing.T) {
	row := map[string]string{"NULL": "NULL"}
	for name, tc := range map[string]struct {
		change func(Database)
		want   string
	}{
		"extra server": {func(db Database) {
			db["NTP_SERVER"] = map[string]map[string]string{"10.0.0.1": row, "10.0.0.9": row}
		}, "NTP_SERVER|10.0.0.9"},
		"global input": {func(db Database) {
			db["NTP"] = map[string]map[string]string{"global": {"src_intf": "Loopback0"}}
			db["NTP_SERVER"] = nil
		}, "NTP|global (src_intf)"},
		"nothing foreign": {func(db Database) { db["NTP"], db["NTP_SERVER"] = nil, nil }, ""},
	} {
		t.Run(name, func(t *testing.T) {
			f := newChronyFixture(t)
			tc.change(f.db)
			before := cloneDB(f.db)
			_, err := f.engine.EnsureWithin(txn.Within(t.Context()), ntpRequest("1", nil))
			if tc.want == "" {
				if err != nil || f.db["NTP_SERVER"]["10.0.0.1"] == nil {
					t.Fatalf("a server was not added to a switch without one: %v %v", err, f.db)
				}
				return
			}
			if !errors.Is(err, ErrForeign) || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "10.0.0.1 ") {
				t.Fatalf("%v, want a refusal that names %s", err, tc.want)
			}
			if !scopedEqual(before, f.db, HostTables...) || f.restarts != 0 {
				t.Fatalf("the refused claim changed the switch: %v", f.db)
			}
		})
	}
}

// Rows that appear between the checks and the write are refused as well: the
// check runs on the snapshot that the compare-and-swap compares with.
func TestFirstClaimChecksTheSnapshotItWrites(t *testing.T) {
	s := newSystemTransaction(t)
	load, loads := s.f.n.Load, 0
	refused := 0
	for at := 1; ; at++ {
		s.f.db["SNMP_COMMUNITY"] = map[string]map[string]string{}
		loads = 0
		s.f.n.Load = func(ctx context.Context) (Database, error) {
			if loads++; loads == at {
				s.f.db["SNMP_COMMUNITY"] = map[string]map[string]string{"late": {"TYPE": "RO"}}
			}
			return load(ctx)
		}
		applied := false
		cas := s.f.n.CAS
		s.f.n.CAS = func(ctx context.Context, before, after Database) error {
			applied = true
			if before["SNMP_COMMUNITY"]["late"] != nil && after["SNMP_COMMUNITY"]["late"] == nil {
				t.Errorf("load %d: the late community was removed", at)
			}
			return cas(ctx, before, after)
		}
		_, err := s.f.engine.EnsureWithin(txn.Within(t.Context()), s.f.request(SNMP{Location: "public", Community: "declared"}))
		s.f.n.CAS = cas
		if errors.Is(err, ErrForeign) {
			refused++
		}
		if applied {
			break
		}
		// A claim that a refusal in the apply left is the transaction's to
		// restore; here it is dropped.
		_ = os.Remove(filepath.Join(s.f.dir, "host.json"))
	}
	if refused < 3 {
		t.Fatalf("only %d loads were checked", refused)
	}
}

// The deliberate takeover: declare what the switch has, then change it. An
// owner changes and removes its rows without a refusal.
func TestOwnerChangesAdoptedSystem(t *testing.T) {
	s := newSystemTransaction(t)
	s.f.db["SNMP_COMMUNITY"] = map[string]map[string]string{"original": {"TYPE": "RO"}}
	s.f.settle(SNMP{Location: "public", Community: "original"})
	q := s.f.request(SNMP{Location: "public", Community: "original"})
	s.adopt(t, 1, q)
	for i, snmp := range []SNMP{{Location: "rack-7", Community: "changed"}, {Location: "rack-7"}} {
		q = s.f.request(snmp)
		q.Revision = string(rune('2' + i))
		s.adopt(t, int64(i+2), q)
	}
	if len(s.f.db["SNMP_COMMUNITY"]) != 0 || s.f.db["SNMP"]["LOCATION"]["Location"] != "rack-7" {
		t.Fatalf("not changed: %v", s.f.db)
	}
}

// A switch that an earlier switchlet manages has no record of the claimed
// parts. Its claim and activation receipt prove them: a change after the
// upgrade is not refused. A part without a receipt is a first claim.
func TestUpgradeKeepsSystemOwnership(t *testing.T) {
	for _, receipt := range []bool{true, false} {
		s := newSystemTransaction(t)
		s.adopt(t, 1, s.f.request(SNMP{Location: "public"}))
		if err := s.f.n.removeRuntime(systemClaimsFile); err != nil {
			t.Fatal(err)
		}
		if !receipt {
			if err := s.f.n.removeRuntime("snmp.receipt.json"); err != nil {
				t.Fatal(err)
			}
		}
		q := s.f.request(SNMP{Location: "rack-7", Community: "new"})
		q.Revision = "2"
		if r := s.applySystem(t, 2, q); (r.Outcome == txn.OutcomeApplied) != receipt {
			t.Fatalf("receipt %v: %+v", receipt, r)
		}
	}
}

// An earlier release left an activation receipt also for a part whose first
// generation was rolled back. The restored bootstrap file shows that SNMP is
// not the operator's.
func TestUpgradeAfterARolledBackPartIsAFirstClaim(t *testing.T) {
	s := newSystemTransaction(t)
	q := s.f.request(SNMP{Location: "public", Community: "mine"})
	if r, err := s.engine.Apply(t.Context(), s.plan(1, q), "c1"); err != nil || r.Outcome != txn.OutcomeAwaitingConfirmation {
		t.Fatalf("%+v %v", r, err)
	}
	s.clock.seconds += SystemDeadline.Seconds()
	if done, err := s.engine.Expire(t.Context()); !done || err != nil {
		t.Fatal(done, err)
	}
	if err := s.f.n.removeRuntime(systemClaimsFile); err != nil {
		t.Fatal(err)
	}
	tables, err := s.f.n.unclaimedTables(&claim{Owner: q.Owner, Target: q.Target, Revision: "0"}, q)
	if err != nil || !reflect.DeepEqual(tables, snmpTables) {
		t.Fatalf("SNMP counts as claimed: %v %v", tables, err)
	}
}

// A row that no object can declare is named too, in place of the planner's
// general refusal.
func TestFirstClaimNamesUndeclarableRows(t *testing.T) {
	db := Database{
		"NTP":            {"global": {"authentication": "enabled"}},
		"NTP_SERVER":     {"10.0.0.1": {"iburst": "on"}, "10.0.0.2": {"NULL": "NULL"}},
		"SNMP_COMMUNITY": {"writer": {"TYPE": "RW"}, "reader": {"TYPE": "RO"}},
		"MGMT_INTERFACE": {"eth0|192.0.2.1/24": {"forced_mgmt_routes": "x"}},
	}
	err := refuseUndeclarable(withFirstClaim(t.Context(), HostTables), "System", db)
	if !errors.Is(err, ErrForeign) {
		t.Fatal(err)
	}
	for _, want := range []string{"NTP|global (", "NTP_SERVER|10.0.0.1 (", "SNMP_COMMUNITY (1 row,", "MGMT_INTERFACE|eth0|192.0.2.1/24 (", snmpBootstrapPath} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("%q does not contain %q", err, want)
		}
	}
	for _, not := range []string{"10.0.0.2", "writer", "reader"} {
		if strings.Contains(err.Error(), not) {
			t.Errorf("%q contains %q", err, not)
		}
	}
	if err := refuseUndeclarable(t.Context(), "System", db); err != nil {
		t.Errorf("an owner: %v", err)
	}
	f := newChronyFixture(t)
	f.db["NTP_SERVER"] = db["NTP_SERVER"]
	if _, err := f.engine.EnsureWithin(txn.Within(t.Context()), ntpRequest("1", nil)); !errors.Is(err, ErrForeign) || !strings.Contains(err.Error(), "NTP_SERVER|10.0.0.1 (") {
		t.Errorf("EnsureWithin: %v", err)
	}
}

// Claiming NTP does not claim SNMP, also not after a generation that added
// SNMP was rolled back.
func TestSystemPartsAreClaimedSeparately(t *testing.T) {
	s := newSystemTransaction(t)
	n := s.f.n
	owned := &claim{Owner: "system-owner", Target: "switch", Revision: "1"}
	both := Request{Kind: "System", Owner: "system-owner", Target: "switch", Revision: "2", System: &System{NTP: &NTP{}, SNMP: &SNMP{}}}
	ntpOnly := both
	ntpOnly.Revision, ntpOnly.System = "1", &System{NTP: &NTP{}}
	unclaimed := func(c *claim, q Request) []string {
		t.Helper()
		tables, err := n.unclaimedTables(c, q)
		if err != nil {
			t.Fatal(err)
		}
		return tables
	}
	if got := unclaimed(nil, both); len(got) != 5 {
		t.Fatalf("no claim: %v", got)
	}
	if err := n.recordSystemClaim(nil, ntpOnly); err != nil {
		t.Fatal(err)
	}
	if got := unclaimed(owned, both); !reflect.DeepEqual(got, snmpTables) {
		t.Fatalf("NTP is claimed: %v", got)
	}
	if err := n.recordSystemClaim(owned, both); err != nil {
		t.Fatal(err)
	}
	if got := unclaimed(requestClaim(both), both); len(got) != 0 {
		t.Fatalf("both are claimed: %v", got)
	}
	// The rollback restores only the claim in host.json.
	if got := unclaimed(owned, both); !reflect.DeepEqual(got, snmpTables) {
		t.Fatalf("rolled back to the NTP claim: %v", got)
	}
	// A new SwitchConfig counts its generations from 1 again. The same revision
	// with other parts proves only what both have until it is confirmed.
	again := both
	again.Revision = "1"
	if err := n.recordSystemClaim(owned, again); err != nil {
		t.Fatal(err)
	}
	if got := unclaimed(owned, both); !reflect.DeepEqual(got, snmpTables) {
		t.Fatalf("same revision: %v", got)
	}
	if err := n.settleSystemClaim(owned); err != nil {
		t.Fatal(err)
	}
	if got := unclaimed(owned, both); len(got) != 0 {
		t.Fatalf("same revision, confirmed: %v", got)
	}
	// An unreadable record is a refusal, not a first or a later claim.
	if err := os.WriteFile(filepath.Join(n.stateDir, systemClaimsFile), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := n.unclaimedTables(owned, both); !errors.Is(err, ErrStorage) {
		t.Fatalf("unreadable record: %v", err)
	}
}

func TestForeignManagementRows(t *testing.T) {
	db := Database{"MGMT_INTERFACE": {
		"eth0|192.0.2.10/24":  {"gwaddr": "192.0.2.1"},
		"eth0|2001:db8::1/64": {"NULL": "NULL"},
		"other|192.0.2.99/24": {"gwaddr": "192.0.2.9"},
	}}
	kept := []Address{{Prefix: "192.0.2.10/24", Gateway: "192.0.2.1"}, {Prefix: "2001:db8::1/64"}}
	for name, tc := range map[string]struct {
		addresses []Address
		want      []string
	}{
		"same":            {kept, nil},
		"gateway added":   {[]Address{kept[0], {Prefix: "2001:db8::1/64", Gateway: "2001:db8::2"}}, nil},
		"address added":   {append([]Address{{Prefix: "198.51.100.1/24"}}, kept...), nil},
		"address dropped": {kept[:1], []string{"MGMT_INTERFACE|eth0|2001:db8::1/64"}},
		"gateway changed": {[]Address{{Prefix: "192.0.2.10/24", Gateway: "192.0.2.2"}, kept[1]}, []string{"MGMT_INTERFACE|eth0|192.0.2.10/24 (gwaddr)"}},
	} {
		after, err := managementDatabase(db, Management{Interface: "eth0", Addresses: tc.addresses})
		if err != nil {
			t.Fatal(name, err)
		}
		if got := foreignRows(db, after, managementTables); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
	}
}

// The refusal of the management interface never tells anybody to remove an
// address or a field by hand: that can cut the switch off.
func TestForeignManagementAdvice(t *testing.T) {
	const address = "eth0|192.0.2.10/24"
	ctx := withFirstClaim(t.Context(), managementTables)
	db := Database{"MGMT_INTERFACE": {address: {"gwaddr": "192.0.2.1"}}}
	declarable := refuseForeign(ctx, "Management", db, Database{})
	db["MGMT_INTERFACE"][address]["forced_mgmt_routes"] = "x"
	for name, tc := range map[string]struct {
		err  error
		want []string
	}{
		"an address the object does not have": {declarable, []string{"Declare the addresses and gateways in the object as they are on the switch, and change them in the object after that generation is applied", "Do not remove an address on the switch by hand"}},
		"a field an object cannot declare":    {refuseUndeclarable(ctx, "Management", db), []string{"Set the object to Observe", "Do not remove these rows or their fields by hand", "\"Settings of eth0 that an object cannot declare\" in docs/usage/host-resources.md"}},
	} {
		if !errors.Is(tc.err, ErrForeign) || strings.Contains(tc.err.Error(), "To give them up") {
			t.Errorf("%s: %v", name, tc.err)
			continue
		}
		for _, want := range append(tc.want, "MGMT_INTERFACE|"+address) {
			if !strings.Contains(tc.err.Error(), want) {
				t.Errorf("%s: no %q in %v", name, want, tc.err)
			}
		}
	}
	if docs, err := os.ReadFile("../../../docs/usage/host-resources.md"); err != nil || !strings.Contains(string(docs), "\n### Settings of eth0 that an object cannot declare\n") {
		t.Errorf("the message names a section that the docs do not have: %v", err)
	}
	if err := refuseForeign(withFirstClaim(t.Context(), ntpTables), "System", Database{"NTP_SERVER": {"192.0.2.7": {"NULL": "NULL"}}}, Database{}); err == nil || !strings.Contains(err.Error(), "To give them up, remove them from CONFIG_DB on the switch by hand, then") {
		t.Errorf("system settings: %v", err)
	}
}
