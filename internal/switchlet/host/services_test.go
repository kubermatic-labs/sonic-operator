// SPDX-License-Identifier: Apache-2.0
package host

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn/txntest"
)

const berlin = "Europe/Berlin"

// servicesSwitch models what SONiC does with the syslog, DNS and time zone
// rows: hostcfgd restarts rsyslog-config and resolv-config and sets the time
// zone, and ignores a time zone that is removed.
type servicesSwitch struct {
	db         Database
	files      map[string][]byte
	forwarders []forwarder
	// leases are the servers from DHCP, in effect without static ones.
	leases, search []string
	nameservers    []string
	// head are the servers in resolv.conf.d/head, which are always used.
	head []string
	zone string
	// hostcfgd is whether it reacts; broken units do nothing when restarted.
	hostcfgd bool
	broken   []string
	// calls are the programs that change something.
	calls []string
	// writes counts the CONFIG_DB writes.
	writes int
	// left is how many operations still succeed; negative: all.
	left   int
	failed bool
	dir    string
	// savedBefore is the saved configuration of the last snapshot.
	savedBefore string
}

func newServicesSwitch(t *testing.T, db Database) *servicesSwitch {
	t.Helper()
	s := &servicesSwitch{db: cloneDB(db), files: map[string][]byte{}, zone: "UTC", hostcfgd: true, left: -1, dir: t.TempDir()}
	if s.db[metadataTable] == nil {
		s.db[metadataTable] = map[string]map[string]string{"localhost": {"timezone": "UTC"}}
	}
	if zone := s.db[metadataTable]["localhost"]["timezone"]; zone != "" {
		s.zone = zone
	}
	_ = os.Chmod(s.dir, 0o700)
	s.save()
	s.render()
	return s
}

func (s *servicesSwitch) save() { s.files["/etc/sonic/config_db.json"], _ = json.Marshal(s.db) }

func (s *servicesSwitch) renderSyslog() {
	s.forwarders = []forwarder{}
	for _, a := range slices.Sorted(maps.Keys(s.db[syslogTable])) {
		row := s.db[syslogTable][a]
		f := forwarder{Target: a, Port: "514", Protocol: "udp", Severity: "*"}
		if v := s.db[syslogConfigTable]["GLOBAL"]["severity"]; v != "" {
			f.Severity = v
		}
		for field, to := range map[string]*string{"port": &f.Port, "protocol": &f.Protocol, "severity": &f.Severity} {
			if row[field] != "" {
				*to = row[field]
			}
		}
		s.forwarders = append(s.forwarders, f)
	}
}

func (s *servicesSwitch) renderDNS() {
	if s.nameservers = slices.Sorted(maps.Keys(s.db[dnsTable])); len(s.nameservers) == 0 {
		s.nameservers = append([]string{}, s.leases...)
	}
	s.nameservers = append(append([]string{}, s.head...), s.nameservers...)
}

func (s *servicesSwitch) render() { s.renderSyslog(); s.renderDNS() }

func (s *servicesSwitch) op(do func() error) error {
	if s.left < 0 {
		return do()
	}
	if s.left == 0 {
		if !s.failed {
			s.failed = true
			_ = do()
		}
		return errBackend
	}
	s.left--
	return do()
}

func (s *servicesSwitch) run(_ context.Context, args []string, _ []byte) (out []byte, err error) {
	err = s.op(func() error {
		switch joined := strings.Join(args, " "); {
		case args[0] == "python3" && args[2] == servicesProbe:
			state := servicesState{Forwarders: s.forwarders, Loaded: true, Nameservers: s.nameservers, Zone: s.zone,
				ZoneFound: slices.Contains([]string{"UTC", berlin, "Asia/Tokyo"}, args[3]), ZoneRuns: s.zone == args[3]}
			if len(s.db[dnsTable]) == 0 {
				state.DHCP, state.DHCPSearch, state.Search = s.leases, s.search, s.search
			}
			out, _ = json.Marshal(state)
			return nil
		case len(args) == 3 && (args[0] == "systemctl" || args[0] == "timedatectl"):
			s.calls = append(s.calls, joined)
			if slices.Contains(s.broken, args[2]) {
				return nil
			}
			switch joined {
			case "systemctl restart " + rsyslogConfigService:
				s.renderSyslog()
			case "systemctl restart " + resolvConfigService:
				s.renderDNS()
			case "systemctl restart " + rsyslogService:
			case "timedatectl set-timezone " + args[2]:
				s.zone = args[2]
			default:
				return ErrNative
			}
			return nil
		}
		return ErrNative
	})
	return out, err
}

// open returns a new engine, as a restarted switchlet or the watchdog has it.
func (s *servicesSwitch) open(t *testing.T) *Engine {
	t.Helper()
	n := &Native{
		Load:                 func(context.Context) (Database, error) { return cloneDB(s.db), nil },
		WithMutation:         func(_ context.Context, fn func() error) error { return fn() },
		WithTransactionLocks: func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) },
		Run:                  s.run,
		ReadFile: func(path string) ([]byte, error) {
			if b, ok := s.files[path]; ok {
				return b, nil
			}
			return nil, os.ErrNotExist
		},
		services: servicesTiming{poll: 100 * time.Microsecond, wait: time.Millisecond},
	}
	n.CAS = func(_ context.Context, _, after Database) error {
		return s.op(func() error {
			s.writes++
			s.db = cloneDB(after)
			// Redis has no empty table.
			maps.DeleteFunc(s.db, func(_ string, rows map[string]map[string]string) bool { return len(rows) == 0 })
			if s.hostcfgd {
				s.render()
				if zone := s.db[metadataTable]["localhost"]["timezone"]; zone != "" {
					s.zone = zone
				}
			}
			return nil
		})
	}
	n.Save = func(context.Context) error { return s.op(func() error { s.save(); return nil }) }
	n.Persist = n.Save
	e, err := NewEngine(s.dir, n)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func (s *servicesSwitch) running(t *testing.T) string {
	t.Helper()
	b, err := json.MarshalIndent(map[string]any{"db": s.db, "forwarders": s.forwarders, "nameservers": s.nameservers, "zone": s.zone}, "", " ")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func (s *servicesSwitch) ensure(t *testing.T, q Request) (Result, error) {
	t.Helper()
	return s.open(t).EnsureWithin(txn.Within(t.Context()), q)
}

func (s *servicesSwitch) group(t *testing.T) txn.Group {
	t.Helper()
	groups, err := s.open(t).TransactionGroups()
	if err != nil {
		t.Fatal(err)
	}
	return groups[slices.IndexFunc(groups, func(g txn.Group) bool { return g.Name() == ServicesTableGroup })]
}

func servicesRequest(s System) Request {
	return Request{Kind: "System", Owner: "system-owner", Target: "switch", Revision: "1", System: &s}
}

func allServices() System {
	return System{
		Syslog:   &Syslog{Servers: []SyslogServer{{Address: "192.0.2.10"}, {Address: "2001:db8::10", Port: 1514, Protocol: "tcp", Severity: "warn"}}},
		DNS:      &DNS{Servers: []string{"192.0.2.53", "2001:db8::53"}, ReplaceDHCP: true},
		TimeZone: berlin,
	}
}

func rows(table string, in ...string) Database {
	out := Database{table: {}}
	for _, row := range in {
		out[table][row] = map[string]string{"NULL": "NULL"}
	}
	return out
}

// savingGroup is the system group, whose snapshot has the claim, with the part
// of the network group that every plan has: it saves the restored
// configuration when the saved one changed.
type savingGroup struct {
	txn.Group
	s *servicesSwitch
	n *Native
}

func (g savingGroup) Deadline() time.Duration { return 0 }
func (g savingGroup) Snapshot(ctx context.Context) ([]byte, error) {
	g.s.savedBefore = string(g.s.files["/etc/sonic/config_db.json"])
	return g.Group.Snapshot(ctx)
}
func (g savingGroup) Restore(ctx context.Context, snapshot []byte) error {
	err := g.Group.Restore(ctx, snapshot)
	if err == nil && string(g.s.files["/etc/sonic/config_db.json"]) != g.s.savedBefore {
		err = g.n.Save(ctx)
	}
	return err
}

type defaultDeadline struct{ txn.Group }

func (defaultDeadline) Deadline() time.Duration { return 0 }

// The table group passes the shared crash suite with a change of all three
// settings, also when hostcfgd does not react: after every interruption the
// rows, the forwarders, the DNS servers from DHCP and the time zone are back.
func TestServicesTransactionGroupSuite(t *testing.T) {
	for name, hostcfgd := range map[string]bool{"hostcfgd": true, "without hostcfgd": false} {
		t.Run(name, func(t *testing.T) {
			txntest.TestGroup(t, func(t *testing.T) *txntest.Switch {
				s := newServicesSwitch(t, rows(syslogTable, "192.0.2.10"))
				s.leases, s.hostcfgd = []string{"198.51.100.53"}, hostcfgd
				s.render()
				var e *Engine
				return &txntest.Switch{
					Open: func(t *testing.T) txn.Group { return defaultDeadline{s.group(t)} },
					Before: func(t *testing.T) []txn.Group {
						e = s.open(t)
						n := e.backend.(*Native)
						return []txn.Group{savingGroup{&hostGroup{e: e, n: n}, s, n}}
					},
					Steps: []func(context.Context) error{func(ctx context.Context) error {
						out, err := e.EnsureWithin(ctx, servicesRequest(allServices()))
						if err == nil && (!out.ConfigurationVerified || !out.RuntimeVerified) {
							err = errors.New("not verified")
						}
						return err
					}},
					Running: s.running,
					Saved:   func(*testing.T) string { return string(s.files["/etc/sonic/config_db.json"]) },
					Foreign: func(*testing.T) {
						s.db["MGMT_INTERFACE"] = map[string]map[string]string{"eth0|192.0.2.9/24": {"gwaddr": "192.0.2.1"}}
					},
					Reboot: func(t *testing.T) {
						s.db = Database{}
						if err := json.Unmarshal(s.files["/etc/sonic/config_db.json"], &s.db); err != nil {
							t.Fatal(err)
						}
						s.render()
					},
					FailAfter: func(_ *testing.T, n int) func() bool {
						s.left, s.failed = n, false
						return func() bool { s.left = -1; return s.failed }
					},
				}
			})
		})
	}
}

// Settings that are on the switch already are claimed without a write and
// without a restart.
func TestServicesAdoptedWithoutAChange(t *testing.T) {
	s := newServicesSwitch(t, Database{
		syslogTable:   {"192.0.2.10": {"NULL": "NULL"}, "2001:db8::10": {"port": "1514", "protocol": "tcp", "severity": "warn"}},
		dnsTable:      rows(dnsTable, "192.0.2.53", "2001:db8::53")[dnsTable],
		metadataTable: {"localhost": {"timezone": berlin}},
	})
	before := s.running(t)
	out, err := s.ensure(t, servicesRequest(allServices()))
	if err != nil || !out.ConfigurationVerified || !out.RuntimeVerified || !out.PersistenceVerified {
		t.Fatalf("%+v %v", out, err)
	}
	if s.writes != 0 || len(s.calls) != 0 || s.running(t) != before {
		t.Fatalf("the adoption changed the switch: %d writes, %q", s.writes, s.calls)
	}
	// From then on the owner replaces the whole set.
	q := allServices()
	q.Syslog.Servers, q.DNS.Servers, q.TimeZone = nil, []string{"192.0.2.54"}, "Asia/Tokyo"
	if _, err := s.ensure(t, servicesRequest(q)); err != nil {
		t.Fatal(err)
	}
	if len(s.forwarders) != 0 || !slices.Equal(s.nameservers, []string{"192.0.2.54"}) || s.zone != "Asia/Tokyo" {
		t.Fatal(s.running(t))
	}
}

// A first claim replaces nothing that somebody else set, in CONFIG_DB or only
// in the running system, and says what it found.
func TestServicesFirstClaimRefusesForeignSettings(t *testing.T) {
	syslog := System{Syslog: &Syslog{Servers: []SyslogServer{{Address: "192.0.2.10"}}}}
	dns := System{DNS: &DNS{Servers: []string{"192.0.2.53"}}}
	force := System{DNS: &DNS{Servers: []string{"192.0.2.53"}, ReplaceDHCP: true}}
	zone := System{TimeZone: berlin}
	for name, tt := range map[string]struct {
		db     Database
		change func(*servicesSwitch)
		want   System
		names  []string
	}{
		"another syslog server": {db: rows(syslogTable, "192.0.2.99"), want: syslog, names: []string{"SYSLOG_SERVER|192.0.2.99"}},
		"another port":          {db: Database{syslogTable: {"192.0.2.10": {"port": "1514"}}}, want: syslog, names: []string{"SYSLOG_SERVER|192.0.2.10 (port)"}},
		"a syslog filter":       {db: Database{syslogTable: {"192.0.2.10": {"filter": "include", "filter_regex": "x"}}}, want: syslog, names: []string{"SYSLOG_SERVER|192.0.2.10 (has settings that an object cannot declare)"}},
		"a syslog server in the file": {
			change: func(s *servicesSwitch) {
				s.forwarders = append(s.forwarders, forwarder{Target: "192.0.2.98", Port: "514", Protocol: "udp"})
			},
			want: syslog, names: []string{"/etc/rsyslog.conf 192.0.2.98"},
		},
		"another DNS server": {db: rows(dnsTable, "192.0.2.99"), want: force, names: []string{"DNS_NAMESERVER|192.0.2.99"}},
		"DNS from DHCP": {
			change: func(s *servicesSwitch) {
				s.leases, s.search = []string{"198.51.100.53"}, []string{"example.com"}
				s.render()
			},
			want: dns, names: []string{"DNS server from DHCP 198.51.100.53", "search domain from DHCP example.com", "spec.dns.replaceDHCP"},
		},
		"a DNS server set by hand": {
			change: func(s *servicesSwitch) { s.nameservers = []string{"192.0.2.97"} },
			want:   force, names: []string{"/etc/resolv.conf 192.0.2.97", "/etc/resolvconf/resolv.conf.d", "systemctl restart resolv-config"},
		},
		"another time zone":         {db: Database{metadataTable: {"localhost": {"timezone": "Asia/Tokyo"}}}, want: zone, names: []string{"DEVICE_METADATA|localhost (timezone)"}},
		"another running time zone": {change: func(s *servicesSwitch) { s.zone = "Asia/Tokyo" }, want: zone, names: []string{"the running time zone Asia/Tokyo"}},
	} {
		t.Run(name, func(t *testing.T) {
			s := newServicesSwitch(t, tt.db)
			if tt.change != nil {
				tt.change(s)
			}
			before := s.running(t)
			_, err := s.ensure(t, servicesRequest(tt.want))
			if !errors.Is(err, ErrForeign) {
				t.Fatalf("not refused: %v", err)
			}
			for _, v := range tt.names {
				if !strings.Contains(err.Error(), v) {
					t.Errorf("%q does not name %q", err, v)
				}
			}
			if s.running(t) != before || s.writes != 0 || len(s.calls) != 0 {
				t.Error("the refused claim changed the switch")
			}
		})
	}
}

// A server in resolvconf's head file stays in use next to the static ones. It
// is refused, can be declared, and has to be removed from the file before it
// can be replaced: the message says so in either case.
func TestServicesDNSServerInResolvconfHead(t *testing.T) {
	s := newServicesSwitch(t, nil)
	s.head, s.leases = []string{"192.0.2.8"}, []string{"198.51.100.53"}
	s.render()
	before := s.running(t)
	request := func(revision, server string) Request {
		q := servicesRequest(System{DNS: &DNS{Servers: []string{server}, ReplaceDHCP: true}})
		q.Revision = revision
		return q
	}
	if _, err := s.ensure(t, request("1", "192.0.2.53")); !errors.Is(err, ErrForeign) || !strings.Contains(err.Error(), "192.0.2.8") || strings.Contains(err.Error(), "198.51.100.53") || s.running(t) != before {
		t.Fatalf("not refused: %v", err)
	}
	if out, err := s.ensure(t, request("2", "192.0.2.8")); err != nil || !out.RuntimeVerified {
		t.Fatalf("declaring it: %+v %v", out, err)
	}
	if _, err := s.ensure(t, request("3", "192.0.2.53")); !errors.Is(err, ErrServices) || !strings.Contains(err.Error(), "/etc/resolvconf/resolv.conf.d") {
		t.Fatalf("replacing it while the file has it: %v", err)
	}
	s.head = nil
	s.render()
	if out, err := s.ensure(t, request("4", "192.0.2.53")); err != nil || !out.RuntimeVerified || !slices.Equal(s.nameservers, []string{"192.0.2.53"}) {
		t.Fatalf("after its removal: %+v %v %v", out, err, s.nameservers)
	}
}

// A server in /etc/rsyslog.conf or in a row is known to a first claim only if a
// declared server renders to exactly it. What SONiC rendered from a declared
// row always does.
func TestServicesFirstClaimComparesSyslogServers(t *testing.T) {
	const a = "192.0.2.10"
	row := func(fields map[string]string) Database { return Database{syslogTable: {a: fields}} }
	with := func(db Database, severity string) Database {
		db[syslogConfigTable] = map[string]map[string]string{"GLOBAL": {"severity": severity}}
		return db
	}
	plain := map[string]string{"NULL": "NULL"}
	for name, tt := range map[string]struct {
		db   Database
		conf []forwarder // instead of what SONiC renders
		want SyslogServer
		// names is what the refusal has; none: it is accepted.
		names []string
	}{
		"another port and protocol":     {conf: []forwarder{{a, "1514", "tcp", "*", ""}}, names: []string{a + " (port 1514, protocol tcp, severity debug"}},
		"another port":                  {conf: []forwarder{{a, "1514", "udp", "*", ""}}, names: []string{"port 1514"}},
		"another protocol":              {conf: []forwarder{{a, "514", "tcp", "*", ""}}, names: []string{"protocol tcp"}},
		"another severity":              {conf: []forwarder{{a, "514", "udp", "crit", ""}}, want: SyslogServer{Severity: "warn"}, names: []string{"severity crit"}},
		"undeclared severity":           {conf: []forwarder{{a, "514", "udp", "warn", ""}}, names: []string{"severity warn"}},
		"undeclared, not the switch's":  {db: with(Database{}, "warn"), conf: []forwarder{{a, "514", "udp", "*", ""}}, names: []string{"severity debug"}},
		"a selector for one facility":   {conf: []forwarder{{a, "514", "udp", "auth.info", ""}}, want: SyslogServer{Severity: "info"}, names: []string{"cannot declare"}},
		"no selector":                   {conf: []forwarder{{a, "514", "udp", "", ""}}, names: []string{"cannot declare"}},
		"bound to a device":             {conf: []forwarder{{a, "514", "udp", "*", "mgmt"}}, names: []string{"bound to mgmt"}},
		"two to one address":            {conf: []forwarder{{a, "514", "udp", "*", ""}, {a, "1514", "tcp", "*", ""}}, names: []string{"port 1514, protocol tcp"}},
		"two to one address, both else": {conf: []forwarder{{a, "515", "udp", "*", ""}, {a, "1514", "tcp", "*", ""}}, names: []string{"port 515, protocol udp", "port 1514, protocol tcp"}},
		"not what the row says":         {db: row(plain), conf: []forwarder{{a, "1514", "tcp", "*", ""}}, names: []string{"port 1514, protocol tcp", "systemctl restart rsyslog-config"}},
		"a severity the row has not":    {db: row(plain), conf: []forwarder{{a, "514", "udp", "crit", ""}}, names: []string{"severity crit"}},
		"a port the row has not":        {db: row(plain), want: SyslogServer{Port: 1514}, names: []string{"port 514"}},
		"the same, not rendered yet":    {db: row(plain), conf: []forwarder{}, want: SyslogServer{Port: 1514}, names: []string{"SYSLOG_SERVER|" + a + " (port 514"}},

		"the same without a row":       {conf: []forwarder{{a, "514", "udp", "*", ""}}},
		"the same with every field":    {conf: []forwarder{{a, "1514", "tcp", "warning", ""}}, want: SyslogServer{Port: 1514, Protocol: "tcp", Severity: "warn"}},
		"every message is debug":       {conf: []forwarder{{a, "514", "udp", "*", ""}}, want: SyslogServer{Severity: "debug"}},
		"the switch's severity":        {db: with(Database{}, "warn"), conf: []forwarder{{a, "514", "udp", "warn", ""}}},
		"a rendered row":               {db: row(plain)},
		"a rendered row, global":       {db: with(row(plain), "notice")},
		"a rendered row, every field":  {db: row(map[string]string{"port": "1514", "protocol": "tcp", "severity": "warn"}), want: SyslogServer{Port: 1514, Protocol: "tcp", Severity: "warn"}},
		"a rendered row, port spelled": {db: row(plain), want: SyslogServer{Port: 514, Protocol: "udp"}},
		"a row not rendered yet":       {db: row(plain), conf: []forwarder{}},
	} {
		t.Run(name, func(t *testing.T) {
			s := newServicesSwitch(t, tt.db)
			if tt.conf != nil {
				s.forwarders = tt.conf
			}
			before := s.running(t)
			tt.want.Address = a
			_, err := s.ensure(t, servicesRequest(System{Syslog: &Syslog{Servers: []SyslogServer{tt.want}}}))
			if len(tt.names) == 0 {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if !errors.Is(err, ErrForeign) {
				t.Fatalf("not refused: %v", err)
			}
			for _, v := range tt.names {
				if !strings.Contains(err.Error(), v) {
					t.Errorf("%q does not name %q", err, v)
				}
			}
			if s.running(t) != before || s.writes != 0 || len(s.calls) != 0 {
				t.Error("the refused claim changed the switch")
			}
		})
	}
}

// A newly installed switch gets its settings back without a manual step: the
// time zone of the image and, if the object says so, the servers from DHCP are
// replaced by the first claim.
func TestServicesRestoredAfterAReinstall(t *testing.T) {
	s := newServicesSwitch(t, nil)
	s.leases, s.search = []string{"198.51.100.53"}, []string{"example.com"}
	s.render()
	out, err := s.ensure(t, servicesRequest(allServices()))
	if err != nil || !out.ConfigurationVerified || !out.RuntimeVerified {
		t.Fatalf("%+v %v", out, err)
	}
	if out.PersistenceVerified {
		t.Fatal("an unconfirmed change is reported as saved")
	}
	if len(s.forwarders) != 2 || s.forwarders[1] != (forwarder{Target: "2001:db8::10", Port: "1514", Protocol: "tcp", Severity: "warn"}) || !slices.Equal(s.nameservers, []string{"192.0.2.53", "2001:db8::53"}) || s.zone != berlin {
		t.Fatal(s.running(t))
	}
	if len(s.calls) != 0 {
		t.Fatalf("hostcfgd did it, but the switchlet also ran %q", s.calls)
	}
}

// Each setting is claimed by itself: owning one gives no right to replace
// another.
func TestServicesAreClaimedSeparately(t *testing.T) {
	s := newServicesSwitch(t, rows(syslogTable, "192.0.2.99"))
	if _, err := s.ensure(t, servicesRequest(System{TimeZone: berlin})); err != nil {
		t.Fatal(err)
	}
	q := servicesRequest(System{TimeZone: berlin, Syslog: &Syslog{}})
	q.Revision = "2"
	if _, err := s.ensure(t, q); !errors.Is(err, ErrForeign) || s.db[syslogTable]["192.0.2.99"] == nil {
		t.Fatalf("the syslog server was not protected: %v", err)
	}
}

// A time zone that the switch does not have, or one that a rollback could not
// restore, is refused before anything is written.
func TestServicesRefuseATimeZoneTheyCannotSet(t *testing.T) {
	for zone, tt := range map[string]struct{ running, want string }{
		"Europe/Nowhere": {"UTC", "the switch has no time zone Europe/Nowhere"},
		berlin:           {"", "/etc/localtime is not a link"},
	} {
		s := newServicesSwitch(t, nil)
		s.zone = tt.running
		if _, err := s.ensure(t, servicesRequest(System{TimeZone: zone})); !errors.Is(err, ErrServices) || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: %v", zone, err)
		}
		if s.writes != 0 {
			t.Errorf("%s was written", zone)
		}
	}
}

// Settings that do not take effect fail the generation with their name, and a
// rollback that cannot make the switch run the old ones says so, keeps the
// rows restored and finishes later.
func TestServicesThatDoNotTakeEffect(t *testing.T) {
	s := newServicesSwitch(t, nil)
	s.hostcfgd = false
	s.broken = []string{resolvConfigService}
	snapshot, err := s.group(t).Snapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	before := s.running(t)
	if _, err = s.ensure(t, servicesRequest(allServices())); !errors.Is(err, ErrServices) || !strings.Contains(err.Error(), "does not run the DNS servers (check `systemctl status resolv-config`") {
		t.Fatal(err)
	}
	s.broken = []string{"UTC"}
	for range 2 {
		if err := s.group(t).Restore(t.Context(), snapshot); !errors.Is(err, txn.ErrRestartOwed) || !strings.Contains(err.Error(), "the time zone (check `timedatectl`)") {
			t.Fatal(err)
		}
		if len(s.db[syslogTable])+len(s.db[dnsTable]) != 0 {
			t.Fatal("the rows are not restored")
		}
	}
	s.broken = nil
	if err := s.group(t).Restore(t.Context(), snapshot); err != nil || s.zone != "UTC" {
		t.Fatalf("%s %v", s.zone, err)
	}
	var db Database
	if json.Unmarshal([]byte(before), &struct{ DB *Database }{&db}) != nil || !rowsEqual(db, s.db, serviceTables) {
		t.Fatal("the rows are not those from before")
	}
}

// A severity that did not take effect is not reported as applied: neither a
// changed one nor a removed one, after which the switch's own applies.
func TestServicesSyslogSeverityTakesEffect(t *testing.T) {
	const a = "192.0.2.10"
	for name, tt := range map[string]struct{ global, severity, want string }{
		"changed":                        {"", "warn", "warn"},
		"removed, every message":         {"", "", "*"},
		"removed, the switch's severity": {"notice", "", "notice"},
		"removed, another name of it":    {"warning", "", "warning"},
	} {
		t.Run(name, func(t *testing.T) {
			db := Database{syslogTable: {a: {"severity": "error"}}}
			if tt.global != "" {
				db[syslogConfigTable] = map[string]map[string]string{"GLOBAL": {"severity": tt.global}}
			}
			s := newServicesSwitch(t, db)
			request := func(revision, severity string) Request {
				q := servicesRequest(System{Syslog: &Syslog{Servers: []SyslogServer{{Address: a, Severity: severity}}}})
				q.Revision = revision
				return q
			}
			if _, err := s.ensure(t, request("1", "error")); err != nil {
				t.Fatal(err)
			}
			s.hostcfgd = false
			s.broken = []string{rsyslogConfigService}
			if out, err := s.ensure(t, request("2", tt.severity)); !errors.Is(err, ErrServices) || out.RuntimeVerified {
				t.Fatalf("the switch runs %v: %+v %v", s.forwarders, out, err)
			}
			s.broken = nil
			if out, err := s.ensure(t, request("2", tt.severity)); err != nil || !out.RuntimeVerified || s.forwarders[0].Severity != tt.want {
				t.Fatalf("the switch runs %v: %+v %v", s.forwarders, out, err)
			}
		})
	}
}

// A restore of only a severity is not done before the switch runs it again. A
// severity that CONFIG_DB no longer gives the switch is not waited for.
func TestServicesRestoreASeverity(t *testing.T) {
	const a = "192.0.2.10"
	s := newServicesSwitch(t, Database{syslogTable: {a: {"severity": "warn"}}})
	snapshot, err := s.group(t).Snapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	s.db[syslogTable][a]["severity"] = "error"
	s.render()
	s.hostcfgd = false
	s.broken = []string{rsyslogConfigService}
	if err := s.group(t).Restore(t.Context(), snapshot); !errors.Is(err, txn.ErrRestartOwed) || !strings.Contains(err.Error(), "the syslog servers") {
		t.Fatalf("the switch runs %v: %v", s.forwarders, err)
	}
	s.broken = nil
	if err := s.group(t).Restore(t.Context(), snapshot); err != nil || s.forwarders[0].Severity != "warn" {
		t.Fatalf("the switch runs %v: %v", s.forwarders, err)
	}

	// Set by hand before the generation, and the switch's own changed since.
	s = newServicesSwitch(t, rows(syslogTable, a))
	s.forwarders[0].Severity = "crit"
	if snapshot, err = s.group(t).Snapshot(t.Context()); err != nil {
		t.Fatal(err)
	}
	s.db[syslogConfigTable] = map[string]map[string]string{"GLOBAL": {"severity": "notice"}}
	s.render()
	if err := s.group(t).Restore(t.Context(), snapshot); err != nil || s.forwarders[0].Severity != "notice" {
		t.Fatalf("the switch runs %v: %v", s.forwarders, err)
	}
}

// hostcfgd ignores a removed time zone, so the restore sets it.
func TestServicesRestoreATimeZoneWithoutARow(t *testing.T) {
	s := newServicesSwitch(t, Database{metadataTable: {}})
	snapshot, err := s.group(t).Snapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ensure(t, servicesRequest(System{TimeZone: berlin})); err != nil || s.zone != berlin {
		t.Fatalf("%s %v", s.zone, err)
	}
	if err := s.group(t).Restore(t.Context(), snapshot); err != nil || s.zone != "UTC" || len(s.db[metadataTable]) != 0 {
		t.Fatalf("%s %v %v", s.zone, s.db, err)
	}
}

func TestValidateServices(t *testing.T) {
	server := func(s SyslogServer) System { return System{Syslog: &Syslog{Servers: []SyslogServer{s}}} }
	for name, tt := range map[string]struct {
		s  System
		ok bool
	}{
		"all":                  {allServices(), true},
		"no syslog server":     {System{Syslog: &Syslog{}}, true},
		"host name":            {server(SyslogServer{Address: "log.example.com"}), false},
		"loopback":             {server(SyslogServer{Address: "127.0.0.1"}), false},
		"not canonical":        {server(SyslogServer{Address: "2001:DB8::1"}), false},
		"port":                 {server(SyslogServer{Address: "192.0.2.1", Port: 65536}), false},
		"protocol":             {server(SyslogServer{Address: "192.0.2.1", Protocol: "tls"}), false},
		"severity":             {server(SyslogServer{Address: "192.0.2.1", Severity: "none"}), false},
		"no DNS server":        {System{DNS: &DNS{}}, false},
		"four DNS servers":     {System{DNS: &DNS{Servers: []string{"192.0.2.1", "192.0.2.2", "192.0.2.3", "192.0.2.4"}}}, false},
		"DNS server twice":     {System{DNS: &DNS{Servers: []string{"192.0.2.1", "192.0.2.1"}}}, false},
		"UTC":                  {System{TimeZone: "UTC"}, true},
		"three-part time zone": {System{TimeZone: "America/Argentina/Buenos_Aires"}, true},
		"path as a time zone":  {System{TimeZone: "../../etc/passwd"}, false},
		"option as time zone":  {System{TimeZone: "-x"}, false},
		"nothing":              {System{}, false},
	} {
		if err := ValidateSystem(tt.s); (err == nil) != tt.ok {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// Of DEVICE_METADATA the host tables hold the time zone alone.
func TestSavedMetadataIsOnlyTheTimeZone(t *testing.T) {
	s := newServicesSwitch(t, nil)
	s.files["/etc/sonic/config_db.json"] = []byte(`{"DEVICE_METADATA":{"localhost":{"hostname":"leaf","mac":"02:00:00:00:00:01","timezone":"UTC"},"other":{"timezone":"x"}}}`)
	saved, err := s.open(t).backend.(*Native).saved()
	if err != nil || !scopedEqual(saved, Database{metadataTable: {"localhost": {"timezone": "UTC"}}}, metadataTable) {
		t.Fatalf("%v %v", saved, err)
	}
}

// The probe reads the files as SONiC and administrators write them.
func TestServicesProbe(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("no python3")
	}
	run := func(call, input string) string {
		t.Helper()
		script := servicesProbe[:strings.Index(servicesProbe, "if __name__")] + "\nprint(json.dumps(" + call + "))\n"
		cmd := exec.Command(python, "-I", "-c", script)
		cmd.Stdin = strings.NewReader(input)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		return strings.TrimSpace(string(out))
	}
	const conf = `
$template SONiCForwardFormat,"<%PRI%>%TIMESTAMP:::date-rfc3339% leaf %msg%\n"
#*.* @192.0.2.200:514
#action(type="omfwd" Target="192.0.2.201")
*.*
action(type="omfwd" Target="192.0.2.10" Port="514" Protocol="udp" Template="SONiCForwardFormat")
:msg, !ereregex, "a (b) c"
*.warn
action(type="omfwd" Target="2001:db8::10" Port="1514" Protocol="tcp" Template="SONiCForwardFormat" action.resumeRetryCount="60" queue.type="LinkedList" queue.size="20000" Device="mgmt")
mail.*;*.warn action(type="omfwd" Target="192.0.2.12")
if $programname == "x" then action(type="omfwd" Target="192.0.2.13")
action(type="omprog" binary="/usr/bin/syslog-counter")
*.* @192.0.2.11
auth.info	@@(o)[2001:db8::11]:601;RSYSLOG_SyslogProtocol23Format
$IncludeConfig /etc/rsyslog.d/*.conf
*.*;auth,authpriv.none -/var/log/syslog
`
	var got []forwarder
	if err := json.Unmarshal([]byte(run("forwarders(sys.stdin.read())", conf)), &got); err != nil {
		t.Fatal(err)
	}
	want := []forwarder{
		{"192.0.2.10", "514", "udp", "*", ""}, {"2001:db8::10", "1514", "tcp", "warn", "mgmt"}, {"192.0.2.12", "514", "udp", "mail.*;*.warn", ""},
		{"192.0.2.13", "514", "udp", "", ""}, {"192.0.2.11", "514", "udp", "*", ""}, {"2001:db8::11", "601", "tcp", "auth.info", ""},
	}
	if !slices.Equal(got, want) {
		t.Errorf("forwarders %+v", got)
	}
	file := filepath.Join(t.TempDir(), "resolv.conf")
	if err := os.WriteFile(file, []byte("# Generated\nnameserver 192.0.2.53\nnameserver 2001:db8::53\nsearch a.example b.example\noptions ndots:1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := run("resolver('"+file+"')", ""); got != `[["192.0.2.53", "2001:db8::53"], ["a.example", "b.example"]]` {
		t.Errorf("resolver: %s", got)
	}
	if got := run("resolver('"+file+".missing')", ""); got != `[[], []]` {
		t.Errorf("a missing file: %s", got)
	}
}
