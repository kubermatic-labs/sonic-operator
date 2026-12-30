// SPDX-License-Identifier: Apache-2.0
package host

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/nativeprog"
)

// The syslog servers, the DNS servers and the time zone are the settings that
// SONiC's hostcfgd itself puts into effect when their CONFIG_DB rows change.
// They need no installed host profile: the switchlet renders nothing, and
// verifies what the switch runs.

// ErrServices is the failure of a syslog, DNS or time zone change. Its text
// names what is not in effect and the manual step.
var ErrServices = errors.New("system services")

// Syslog is the complete set of remote syslog servers.
type Syslog struct {
	Servers []SyslogServer `json:"servers"`
}

// SyslogServer is one server. An empty field is left out of CONFIG_DB, where
// SONiC's default applies: port 514, UDP, every severity.
type SyslogServer struct {
	Address  string `json:"address"`
	Port     int    `json:"port,omitempty"`
	Protocol string `json:"protocol,omitempty"`
	Severity string `json:"severity,omitempty"`
}

// DNS is the complete set of DNS servers.
type DNS struct {
	Servers []string `json:"servers"`
	// ReplaceDHCP lets the first claim displace the servers and search domains
	// that the management interface got from DHCP.
	ReplaceDHCP bool `json:"replaceDHCP,omitempty"`
}

const (
	syslogPart   = "syslog"
	dnsPart      = "dns"
	timeZonePart = "timeZone"

	syslogTable   = "SYSLOG_SERVER"
	dnsTable      = "DNS_NAMESERVER"
	metadataTable = "DEVICE_METADATA"

	rsyslogConfigService = "rsyslog-config.service"
	rsyslogService       = "rsyslog.service"
	resolvConfigService  = "resolv-config.service"

	noTimeZone = "-"
)

// serviceTables are the tables of the three settings. Of DEVICE_METADATA the
// host database holds only the field timezone of the row localhost
// (MetadataTimeZone).
var serviceTables = []string{syslogTable, dnsTable, metadataTable}

var (
	timeZoneName     = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_+-]*(/[A-Za-z0-9][A-Za-z0-9_+-]*){0,3}$`)
	syslogSeverities = []string{"debug", "info", "notice", "warn", "error", "crit"}
)

// MetadataTimeZone returns the part of a CONFIG_DB row that the host database
// holds: the row itself, except for DEVICE_METADATA, of which only the time
// zone is a host setting. ok is false when nothing of the row is.
func MetadataTimeZone(table, row string, fields map[string]string) (map[string]string, bool) {
	if table != metadataTable {
		return fields, true
	}
	zone, ok := fields["timezone"]
	if row != "localhost" || !ok {
		return nil, false
	}
	return map[string]string{"timezone": zone}, true
}

// SystemServices returns the host settings of the syslog servers, the DNS servers
// and the time zone.
func SystemServices(syslog *api.SystemSyslog, dns *api.SystemDNS, timeZone string) *System {
	out := &System{TimeZone: timeZone}
	if syslog != nil {
		out.Syslog = &Syslog{Servers: []SyslogServer{}}
		for _, v := range syslog.Servers {
			out.Syslog.Servers = append(out.Syslog.Servers, SyslogServer{Address: v.Address, Port: int(v.Port), Protocol: v.Protocol, Severity: v.Severity})
		}
	}
	if dns != nil {
		out.DNS = &DNS{Servers: append([]string{}, dns.Servers...), ReplaceDHCP: dns.ReplaceDHCP}
	}
	return out
}

func hasServices(s System) bool { return s.Syslog != nil || s.DNS != nil || s.TimeZone != "" }

// needsProfile reports whether s has a setting whose templates the installed
// host profile pins.
func needsProfile(s System) bool { return s.NTP != nil || s.SNMP != nil }

func validateServices(s System) error {
	if s.Syslog != nil {
		if len(s.Syslog.Servers) > 8 {
			return ErrInvalid
		}
		seen := map[string]bool{}
		for _, v := range s.Syslog.Servers {
			if !hostAddress(v.Address) || seen[v.Address] || v.Port < 0 || v.Port > 65535 ||
				!slices.Contains([]string{"", "udp", "tcp"}, v.Protocol) || (v.Severity != "" && !slices.Contains(syslogSeverities, v.Severity)) {
				return ErrInvalid
			}
			seen[v.Address] = true
		}
	}
	if s.DNS != nil {
		// glibc reads three servers, and SONiC's YANG model allows no more.
		if len(s.DNS.Servers) < 1 || len(s.DNS.Servers) > 3 {
			return ErrInvalid
		}
		seen := map[string]bool{}
		for _, v := range s.DNS.Servers {
			if !hostAddress(v) || seen[v] {
				return ErrInvalid
			}
			seen[v] = true
		}
	}
	if s.TimeZone != "" && (len(s.TimeZone) > 64 || !timeZoneName.MatchString(s.TimeZone)) {
		return ErrInvalid
	}
	return nil
}

// Invalid reports whether the syslog servers, the DNS servers or the time zone
// of s are not valid.
func (s System) Invalid() bool { return validateServices(s) != nil }

func hostAddress(v string) bool {
	a, err := netip.ParseAddr(v)
	return err == nil && a.String() == v && a.IsGlobalUnicast() && !a.Is4In6() && a.Zone() == ""
}

// servicesDatabase writes the rows of s to out, a clone of the switch's.
func servicesDatabase(out Database, s System) error {
	if s.Syslog != nil {
		for row, fields := range out[syslogTable] {
			if !rowDeclarable(syslogTable, row, fields) {
				return ErrNative
			}
		}
		out[syslogTable] = map[string]map[string]string{}
		for _, v := range s.Syslog.Servers {
			fields := map[string]string{}
			if v.Port != 0 {
				fields["port"] = strconv.Itoa(v.Port)
			}
			if v.Protocol != "" {
				fields["protocol"] = v.Protocol
			}
			if v.Severity != "" {
				fields["severity"] = v.Severity
			}
			if len(fields) == 0 {
				fields["NULL"] = "NULL"
			}
			out[syslogTable][v.Address] = fields
		}
	}
	if s.DNS != nil {
		for row, fields := range out[dnsTable] {
			if !rowDeclarable(dnsTable, row, fields) {
				return ErrNative
			}
		}
		out[dnsTable] = map[string]map[string]string{}
		for _, v := range s.DNS.Servers {
			out[dnsTable][v] = map[string]string{"NULL": "NULL"}
		}
	}
	if s.TimeZone != "" {
		out[metadataTable] = map[string]map[string]string{"localhost": {"timezone": s.TimeZone}}
	}
	return nil
}

// syslogRowDeclarable: a source address, a VRF or a filter belongs to another
// writer; without them the server would get other messages, or none.
func syslogRowDeclarable(row string, fields map[string]string) bool {
	v := SyslogServer{Address: row, Protocol: fields["protocol"], Severity: fields["severity"]}
	for f, value := range fields {
		switch f {
		case "port":
			port, err := strconv.Atoi(value)
			if err != nil || port < 1 || strconv.Itoa(port) != value {
				return false
			}
			v.Port = port
		case "protocol", "severity":
			if value == "" {
				return false
			}
		case "NULL":
			if value != "NULL" {
				return false
			}
		default:
			return false
		}
	}
	return validateServices(System{Syslog: &Syslog{Servers: []SyslogServer{v}}}) == nil
}

// defaultTimeZone reports whether zone is the one every SONiC image sets
// (init_cfg.json.j2). It is nobody's choice, so a first claim may replace it:
// otherwise no newly installed switch could get its time zone back.
func defaultTimeZone(zone string) bool { return zone == "" || zone == "UTC" || zone == "Etc/UTC" }

// servicesState is what the switch runs, read by servicesProbe.
type servicesState struct {
	Forwarders []forwarder `json:"forwarders"`
	// Loaded: rsyslogd runs and started after its configuration was written.
	Loaded      bool     `json:"loaded"`
	Nameservers []string `json:"nameservers"`
	// Search are the search domains that SONiC did not configure.
	Search []string `json:"search"`
	// DHCP and DHCPSearch are the servers and search domains of the DHCP
	// leases in effect.
	DHCP       []string `json:"dhcp"`
	DHCPSearch []string `json:"dhcpSearch"`
	// Zone is the running time zone, "" when it cannot be told.
	Zone string `json:"zone"`
	// ZoneFound: the switch has the zone the probe was asked for; ZoneRuns: it
	// is the running one, possibly under another name.
	ZoneFound bool `json:"zoneFound"`
	ZoneRuns  bool `json:"zoneRuns"`
}

type forwarder struct {
	Target   string `json:"target"`
	Port     string `json:"port"`
	Protocol string `json:"protocol"`
	Severity string `json:"severity"`
}

func (f forwarder) key() string { return f.Target + " " + f.Port + " " + f.Protocol }

// servicesProbe reads the running syslog, DNS and time zone settings on the
// host. It changes nothing. Its argument is a time zone, or noTimeZone.
//
// The daemons have no interface that reports them: the forwarders come from
// the file rsyslogd was started with, and the DNS servers from the file every
// resolver reads.
const servicesProbe = `
import json, os, re, sys, time
ZONES = '/usr/share/zoneinfo/'
def read(path):
    with open(path, encoding='utf-8', errors='replace') as f: return f.read()
def forwarders(text):
    text = '\n'.join(l for l in text.splitlines() if not l.lstrip().startswith('#'))
    out = []
    for m in re.finditer(r'\baction\s*\(((?:[^()"]|"(?:[^"\\]|\\.)*")*)\)', text):
        p = {k.lower(): v for k, v in re.findall(r'([\w.]+)\s*=\s*"((?:[^"\\]|\\.)*)"', m.group(1))}
        if p.get('type', '').lower() != 'omfwd': continue
        s = re.search(r'\*\.(\S+)\s*$', text[:m.start()])
        out.append(dict(target=p.get('target', ''), port=p.get('port', '514'), protocol=p.get('protocol', 'udp').lower(), severity=s.group(1) if s else ''))
    for m in re.finditer(r'^[ \t]*(\S+)[ \t]+(@@?)(?:\([^)]*\))?(\[[^\]]+\]|[^:;\s]+)(?::(\d+))?', text, re.M):
        out.append(dict(target=m.group(3).strip('[]'), port=m.group(4) or '514', protocol='tcp' if m.group(2) == '@@' else 'udp', severity=m.group(1).rpartition('.')[2]))
    return out
def resolver(path):
    servers, search = [], []
    try: lines = read(path).splitlines()
    except FileNotFoundError: return servers, search
    for f in (l.split() for l in lines):
        if len(f) > 1 and f[0] == 'nameserver': servers.append(f[1])
        elif len(f) > 1 and f[0] in ('search', 'domain'): search += f[1:]
    return servers, search
def loaded(conf):
    for pid in filter(str.isdigit, os.listdir('/proc')):
        try:
            if read('/proc/%s/comm' % pid).strip() != 'rsyslogd': continue
            if not any(l.endswith('/rsyslog.service') for l in read('/proc/%s/cgroup' % pid).splitlines()): continue
            started = int(read('/proc/%s/stat' % pid).rsplit(')', 1)[1].split()[19]) / os.sysconf('SC_CLK_TCK')
        except OSError: continue
        age = time.clock_gettime(time.CLOCK_BOOTTIME) - started
        return time.time() - age >= os.stat(conf).st_mtime - 1
    return False
def zone():
    if not os.path.lexists('/etc/localtime'): return 'UTC'
    if not os.path.islink('/etc/localtime') or not os.path.isfile('/etc/localtime'): return ''
    path = os.path.normpath(os.path.join('/etc', os.readlink('/etc/localtime')))
    return path[len(ZONES):] if path.startswith(ZONES) else ''
def main(want):
    servers, search = resolver('/etc/resolv.conf')
    leases = '/run/resolvconf/interface'
    static = resolver(leases + '/mgmt.static')[1]
    dhcp, dhcpSearch = [], []
    for name in sorted(os.listdir(leases)) if os.path.isdir(leases) else []:
        if name.endswith('.dhclient'):
            s, d = resolver(leases + '/' + name)
            dhcp += s; dhcpSearch += d
    now = zone()
    found = want != '-' and os.path.isfile(ZONES + want)
    runs = found and now != '' and os.path.realpath(ZONES + want) == os.path.realpath(ZONES + now)
    print(json.dumps(dict(forwarders=forwarders(read('/etc/rsyslog.conf')), loaded=loaded('/etc/rsyslog.conf'), nameservers=servers,
        search=[d for d in search if d not in static], dhcp=dhcp, dhcpSearch=dhcpSearch, zone=now, zoneFound=found, zoneRuns=runs)))
if __name__ == '__main__': main(sys.argv[1])
`

func init() {
	nativeprog.AllowHostScript(servicesProbe, func(a []string) bool {
		return len(a) == 1 && (a[0] == noTimeZone || timeZoneName.MatchString(a[0]))
	}, false)
}

// probeServices reads what the switch runs; zone is the time zone to look for,
// or "".
func (n *Native) probeServices(ctx context.Context, zone string) (servicesState, error) {
	var out servicesState
	if zone == "" {
		zone = noTimeZone
	}
	b, err := n.run(ctx, "python3", "-c", servicesProbe, zone)
	if err == nil && (json.Unmarshal(b, &out) != nil || out.Nameservers == nil) {
		err = ErrNative
	}
	if err != nil {
		return out, fmt.Errorf("%w: %w: the running syslog, DNS and time zone settings could not be read (/etc/rsyslog.conf, /etc/resolv.conf, /etc/localtime)", ErrNative, ErrServices)
	}
	return out, nil
}

func sameSet(a, b []string) bool {
	return slices.Equal(slices.Compact(slices.Sorted(slices.Values(a))), slices.Compact(slices.Sorted(slices.Values(b))))
}

func forwarderKeys(in []forwarder) []string {
	out := make([]string, 0, len(in))
	for _, f := range in {
		out = append(out, f.key())
	}
	return out
}

// wantedForwarder is what SONiC renders for v.
func wantedForwarder(v SyslogServer) forwarder {
	out := forwarder{Target: v.Address, Port: "514", Protocol: "udp", Severity: v.Severity}
	if v.Port != 0 {
		out.Port = strconv.Itoa(v.Port)
	}
	if v.Protocol != "" {
		out.Protocol = v.Protocol
	}
	return out
}

func syslogRuns(want Syslog, state servicesState) bool {
	if !state.Loaded || len(want.Servers) != len(state.Forwarders) {
		return false
	}
	for _, v := range want.Servers {
		w := wantedForwarder(v)
		// Without a severity the switch's default applies, which another
		// writer can set (SYSLOG_CONFIG|GLOBAL).
		if !slices.ContainsFunc(state.Forwarders, func(f forwarder) bool {
			return f.key() == w.key() && (w.Severity == "" || f.Severity == w.Severity)
		}) {
			return false
		}
	}
	return true
}

// servicesPending returns the settings of s that the switch does not run.
func servicesPending(s System, state servicesState) []string {
	var out []string
	if s.Syslog != nil && !syslogRuns(*s.Syslog, state) {
		out = append(out, syslogPart)
	}
	if s.DNS != nil && !sameSet(s.DNS.Servers, state.Nameservers) {
		out = append(out, dnsPart)
	}
	if s.TimeZone != "" && !state.ZoneRuns {
		out = append(out, timeZonePart)
	}
	return out
}

func (n *Native) servicesInEffect(ctx context.Context, s System) (bool, error) {
	if !hasServices(s) {
		return true, nil
	}
	state, err := n.probeServices(ctx, s.TimeZone)
	return err == nil && len(servicesPending(s, state)) == 0, err
}

// admitServices refuses, before anything is written, a time zone that the
// switch does not have or whose change could not be rolled back, and a first
// claim that would replace running settings that are not in CONFIG_DB.
func (n *Native) admitServices(ctx context.Context, s System, db Database) error {
	if !hasServices(s) {
		return nil
	}
	state, err := n.probeServices(ctx, s.TimeZone)
	if err != nil {
		return err
	}
	if s.TimeZone != "" {
		if !state.ZoneFound {
			return fmt.Errorf("%w: %w: the switch has no time zone %s (/usr/share/zoneinfo). Declare one that `timedatectl list-timezones` lists on the switch; nothing was written", ErrNative, ErrServices, s.TimeZone)
		}
		if state.Zone == "" && !state.ZoneRuns {
			return fmt.Errorf("%w: %w: the running time zone cannot be told, because /etc/localtime is not a link into /usr/share/zoneinfo, so a rollback could not restore it. Set the zone on the switch with `timedatectl set-timezone`, then change the object so that there is a new generation; nothing was written", ErrNative, ErrServices)
		}
	}
	tables, _ := ctx.Value(firstClaimKey{}).([]string)
	return refuseRunning(s, db, state, tables)
}

// refuseRunning returns an ErrForeign when the first claim of a setting would
// replace what the switch runs without a CONFIG_DB row: servers from DHCP, or
// set by hand in the daemon's file.
func refuseRunning(s System, db Database, state servicesState, unclaimed []string) error {
	var found []string
	missing := func(what string, running []string, known func(string) bool) {
		for _, v := range slices.Compact(slices.Sorted(slices.Values(running))) {
			if !known(v) {
				if !safeID.MatchString(v) {
					v = "(not shown)"
				}
				found = append(found, what+" "+v)
			}
		}
	}
	if s.Syslog != nil && slices.Contains(unclaimed, syslogTable) {
		targets := make([]string, 0, len(state.Forwarders))
		for _, f := range state.Forwarders {
			targets = append(targets, f.Target)
		}
		missing("the syslog server in /etc/rsyslog.conf", targets, func(v string) bool {
			return db[syslogTable][v] != nil || slices.ContainsFunc(s.Syslog.Servers, func(w SyslogServer) bool { return w.Address == v })
		})
	}
	dhcp := 0
	if s.DNS != nil && slices.Contains(unclaimed, dnsTable) {
		kept := func(v string) bool { return db[dnsTable][v] != nil || slices.Contains(s.DNS.Servers, v) }
		missing("the DNS server in /etc/resolv.conf", state.Nameservers, func(v string) bool { return kept(v) || slices.Contains(state.DHCP, v) })
		missing("the search domain in /etc/resolv.conf", state.Search, func(v string) bool { return slices.Contains(state.DHCPSearch, v) })
		if !s.DNS.ReplaceDHCP {
			byHand := len(found)
			missing("the DNS server from DHCP", state.DHCP, kept)
			missing("the search domain from DHCP", state.DHCPSearch, func(string) bool { return false })
			dhcp = len(found) - byHand
		}
	}
	if s.TimeZone != "" && slices.Contains(unclaimed, metadataTable) && !state.ZoneRuns && !defaultTimeZone(state.Zone) {
		if row := db[metadataTable]["localhost"]; row["timezone"] != state.Zone {
			missing("the running time zone", []string{state.Zone}, func(string) bool { return false })
		}
	}
	if len(found) == 0 {
		return nil
	}
	hint := ""
	if dhcp > 0 {
		hint = ". To replace the settings from DHCP, set spec.dns.replaceDHCP of the object"
	}
	return fmt.Errorf("%w: the switch runs system settings that are not the operator's and that the object would replace; none of them was changed: %s. "+
		"To take them over, declare them in the object and change them after that generation is applied. "+
		"To give up a setting made by hand, remove it on the switch, then change the object so that there is a new generation%s",
		ErrForeign, strings.Join(found, ", "), hint)
}

// servicesTiming bounds the wait for hostcfgd, and for the switchlet's own
// restart after it.
type servicesTiming struct{ poll, wait time.Duration }

func (n *Native) timing() servicesTiming {
	if n.services.poll != 0 {
		return n.services
	}
	return servicesTiming{poll: time.Second, wait: 20 * time.Second}
}

// awaitServices polls pending until it returns nothing, at most wait and a
// third of the time ctx has left. confirm asks for a second empty answer: right
// after a write hostcfgd can still be busy with the change before it.
func (n *Native) awaitServices(ctx context.Context, confirm bool, pending func(context.Context) ([]string, error)) ([]string, error) {
	t := n.timing()
	limit := t.wait
	if deadline, ok := ctx.Deadline(); ok {
		limit = min(limit, time.Until(deadline)/3)
	}
	end := time.Now().Add(limit)
	quiet := 0
	for {
		left, err := pending(ctx)
		if err == nil && len(left) == 0 {
			if quiet++; quiet > 1 || !confirm {
				return nil, nil
			}
		} else {
			quiet = 0
		}
		if !time.Now().Before(end) {
			if err == nil && len(left) == 0 {
				return nil, nil
			}
			return left, err
		}
		select {
		case <-ctx.Done():
			return left, ctx.Err()
		case <-time.After(t.poll):
		}
	}
}

// nudgeServices does what hostcfgd does for the settings in parts. zone is the
// time zone to set.
func (n *Native) nudgeServices(ctx context.Context, parts []string, zone string) error {
	run := func(args ...string) error {
		bounded, cancel := context.WithTimeout(ctx, ntpRestartTimeout(ctx))
		defer cancel()
		if _, err := n.run(bounded, args...); err != nil {
			return fmt.Errorf("`%s` failed", strings.Join(args, " "))
		}
		return nil
	}
	var failed []error
	if slices.Contains(parts, timeZonePart) {
		err := run("timedatectl", "set-timezone", zone)
		if err == nil {
			// rsyslogd reads the zone when it starts.
			err = run("systemctl", "restart", rsyslogService)
		}
		failed = append(failed, err)
	}
	if slices.Contains(parts, syslogPart) {
		err := run("systemctl", "restart", rsyslogConfigService)
		if err == nil {
			// SONiC 202511 does not restart rsyslogd when the file is
			// already right, also when rsyslogd has not loaded it.
			err = run("systemctl", "restart", rsyslogService)
		}
		failed = append(failed, err)
	}
	if slices.Contains(parts, dnsPart) {
		failed = append(failed, run("systemctl", "restart", resolvConfigService))
	}
	return errors.Join(failed...)
}

var serviceChecks = map[string]string{
	syslogPart:   "the syslog servers (check `systemctl status rsyslog-config rsyslog` and /etc/rsyslog.conf)",
	dnsPart:      "the DNS servers (check `systemctl status resolv-config` and /etc/resolv.conf)",
	timeZonePart: "the time zone (check `timedatectl`)",
}

func describeServices(parts []string) string {
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		out = append(out, serviceChecks[p])
	}
	return strings.Join(out, ", ")
}

// activateServices waits until hostcfgd has put the rows of s into effect. If
// it does not, it is done here.
func (n *Native) activateServices(ctx context.Context, s System) error {
	if !hasServices(s) {
		return nil
	}
	pending := func(ctx context.Context) ([]string, error) {
		state, err := n.probeServices(ctx, s.TimeZone)
		if err != nil {
			return nil, err
		}
		return servicesPending(s, state), nil
	}
	left, err := n.awaitServices(ctx, false, pending)
	if err != nil || len(left) == 0 {
		return err
	}
	nudged := n.nudgeServices(ctx, left, s.TimeZone)
	if left, err = n.awaitServices(ctx, false, pending); err != nil || len(left) == 0 {
		return err
	}
	err = fmt.Errorf("%w: %w: CONFIG_DB has the declared settings, but the switch does not run %s", ErrNative, ErrServices, describeServices(left))
	if nudged != nil {
		err = fmt.Errorf("%w: %w", err, nudged)
	}
	return err
}

// projectMetadata keeps of the saved DEVICE_METADATA what hostDatabase keeps
// of the running one.
func projectMetadata(rows map[string]map[string]string) map[string]map[string]string {
	rows = maps.Clone(rows)
	for row, fields := range rows {
		if kept, ok := MetadataTimeZone(metadataTable, row, fields); ok {
			rows[row] = kept
		} else {
			delete(rows, row)
		}
	}
	return rows
}
