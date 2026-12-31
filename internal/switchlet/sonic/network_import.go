// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/switchcommand"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/host"
	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
)

// The import reads the running configuration back into specs of the
// operator's kinds. It never guesses: each spec is built from the rows and
// then planned by the planner that applies it, and it is reported only when
// that plan would write nothing. Everything no reported spec covers is a gap,
// down to single fields.

// importStep imports the objects of one kind.
type importStep struct {
	kind string
	run  func(*importer)
}

// importSteps are in the order in which a generation applies the kinds: an
// object follows those it refers to.
func importSteps() []importStep {
	return []importStep{
		{"System", (*importer).system},
		{"Management", (*importer).management},
		{"Port", (*importer).ports},
		{"PortChannel", (*importer).portChannels},
		{networkKindVLAN, (*importer).vlans},
		{"VRF", (*importer).vrfs},
		{"L3Interface", (*importer).l3Interfaces},
		{"StaticRoute", (*importer).staticRoutes},
		{"BGP", (*importer).bgp},
		{"BGPPeer", (*importer).bgpPeers},
		{"VXLANTunnel", (*importer).vxlanTunnels},
		{"VLANVNI", (*importer).vlanVNIs},
		{"EVPN", (*importer).evpn},
		{"EVPNPeer", (*importer).evpnPeers},
		{"DHCPRelay", (*importer).dhcpRelays},
		{"MLAG", (*importer).mlag},
		{"ACLPolicy", (*importer).aclPolicies},
		{"ACLBinding", (*importer).aclBindings},
		{"QoSMap", (*importer).qosMaps},
		{"Scheduler", (*importer).schedulers},
		{"QoSBinding", (*importer).qosBindings},
		{"BufferPool", (*importer).bufferPools},
		{"BufferProfile", (*importer).bufferProfiles},
		{"BufferPG", (*importer).bufferPGs},
		{"BufferQueue", (*importer).bufferQueues},
	}
}

// ImportNotCovered are the kinds the switchlet applies that an import does
// not report, each with the reason. A new kind needs an import step or an
// entry here.
var ImportNotCovered = map[string]string{}

// ImportedKinds returns the kinds an import reports.
func ImportedKinds() []string {
	steps := importSteps()
	out := make([]string, 0, len(steps))
	for _, s := range steps {
		out = append(out, s.kind)
	}
	return out
}

// importLimits are how many objects of a kind one SwitchConfig holds.
var importLimits = map[string]int{
	"Port": 512, "PortChannel": 512, "VRF": 512, "L3Interface": 2048, "StaticRoute": 2048, "BGP": 256, "BGPPeer": 512,
	"VXLANTunnel": 1, "MLAG": 1, "VLANVNI": swtypes.MaxL2VNIs, "ACLPolicy": 64, "QoSMap": 64, "Scheduler": 64, "BufferPool": 16, "BufferProfile": 64,
}

const (
	importMaxLAGMembers   = 64
	importMaxAddresses    = 64
	importMaxPrefixes     = 256
	importMaxRelayServers = 16
	importMaxRouteTargets = 8
	importMaxPortQueues   = 16
	importMaxPortPGs      = 8
	importMaxVLANRanges   = 256
)

// ImportConfig reads the running configuration from one snapshot of
// CONFIG_DB. It only reads. read, if not nil, is called once everything is
// read from the switch: what follows, the planning, works on the snapshot.
func (m *SonicBackend) ImportConfig(ctx context.Context, read func()) (*switchcommand.ImportReport, error) {
	db, _, err := m.vlanChangeSnapshot(ctx)
	if err != nil {
		// The cause could carry a row.
		return nil, errors.New("CONFIG_DB could not be read as one consistent snapshot; run the import again")
	}
	native := m.NewHostNative()
	h := ImportHost{Accepts: func(q host.Request) error { return native.Accepts(ctx, q) }, Read: read}
	h.MakeStep, h.MakeStepErr = native.ReadMakeStep()
	return ImportSnapshot(ctx, db, h)
}

// ImportHost is what an import knows of the switch besides CONFIG_DB.
type ImportHost struct {
	// MakeStep is the switchlet's chrony setting; MakeStepErr says why it is
	// unknown.
	MakeStep    *host.NTPMakeStep
	MakeStepErr error
	// Accepts says why the switch would refuse host settings although they
	// are those in CONFIG_DB. Nil when there is no switch to ask.
	Accepts func(host.Request) error
	// Read is called after the last call of Accepts.
	Read func()
}

// ImportSnapshot imports a snapshot of CONFIG_DB, keyed TABLE|key. It returns
// an error, and never a part of a report, when ctx ends.
func ImportSnapshot(ctx context.Context, db map[string]map[string]string, h ImportHost) (*switchcommand.ImportReport, error) {
	i := &importer{ctx: ctx, db: db, vlanMembers: newNetworkVLANMembers(db), host: h, report: &switchcommand.ImportReport{},
		covered: vlanChangeDB{}, why: vlanChangeDB{}, count: map[string]int{}, accepted: map[string]bool{}, bgpPeerSpecs: map[string]*api.SwitchBGPPeerSpec{}}
	steps := importSteps()
	for _, s := range steps {
		if swtypes.HostKind(s.kind) {
			s.run(i)
		}
	}
	if h.Read != nil {
		h.Read()
	}
	for _, s := range steps {
		if !swtypes.HostKind(s.kind) && ctx.Err() == nil {
			s.run(i)
		}
	}
	i.gaps()
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("the import was stopped before it was complete: %w", err)
	}
	return i.report, nil
}

type importer struct {
	ctx context.Context //nolint:containedctx // one import
	db  vlanChangeDB
	// index holds what rows returns, by prefix.
	index map[string][]string
	// named holds what keyParts returns.
	named map[string]bool
	// vlanMembers answers for every VLAN from one pass over db.
	vlanMembers *networkVLANMembers
	host        ImportHost
	report      *switchcommand.ImportReport
	// covered are the fields that the reported objects hold.
	covered vlanChangeDB
	// why is the reason per row and field that an object was not reported.
	why   vlanChangeDB
	count map[string]int
	// accepted are the reported objects, by kind and target.
	accepted     map[string]bool
	bgpPeerSpecs map[string]*api.SwitchBGPPeerSpec
	// mappings are the reported L2VNIs, by VLAN ID.
	mappings []swtypes.EVPNMappingSnapshot
	// evpnEntries counts the entries under MaxEVPNSingleEntries.
	evpnEntries int
}

// rows returns the keys of a table, or of its rows with a common first part
// (VLAN_MEMBER|Vlan10), without that prefix and sorted.
func (i *importer) rows(table string) []string {
	if i.index == nil {
		i.index = map[string][]string{}
		for _, key := range slices.SortedFunc(maps.Keys(i.db), importCompare) {
			for n := range len(key) {
				if key[n] == '|' {
					i.index[key[:n]] = append(i.index[key[:n]], key[n+1:])
				}
			}
		}
	}
	return i.index[table]
}

// importCompare orders names with numbers by value: Ethernet4 before
// Ethernet16.
func importCompare(a, b string) int {
	digits := func(s string) int {
		n := 0
		for n < len(s) && s[n] >= '0' && s[n] <= '9' {
			n++
		}
		return n
	}
	x, y := a, b
	for x != "" && y != "" {
		n, m := digits(x), digits(y)
		if n > 0 && m > 0 {
			p, q := strings.TrimLeft(x[:n], "0"), strings.TrimLeft(y[:m], "0")
			if c := cmp.Or(cmp.Compare(len(p), len(q)), strings.Compare(p, q)); c != 0 {
				return c
			}
			x, y = x[n:], y[m:]
			continue
		}
		if x[0] != y[0] {
			return cmp.Compare(x[0], y[0])
		}
		x, y = x[1:], y[1:]
	}
	return cmp.Or(cmp.Compare(len(x), len(y)), strings.Compare(a, b))
}

// importCommon is what the switchlet adds to every spec. The names only have
// to be valid and distinct: no planner writes them.
var importCommon = api.NetworkResourceSpec{SwitchRef: api.NetworkSwitchReference{Name: "switch"}, ManagementPolicy: api.NetworkManagementPolicyManage}

// plan returns the rows an object writes, after the same checks as a
// delivery, or why the object does not describe the switch exactly.
func (i *importer) plan(kind, target string, request any) (vlanChangeDB, error) {
	// Without this check, a stopped import would go on planning; its report
	// is dropped.
	if err := i.ctx.Err(); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(request)
	if err != nil {
		return nil, err
	}
	r := &swtypes.NetworkRequest{Kind: kind, OwnerID: swtypes.SwitchletOwnerID(kind, target), Spec: raw}
	if err := swtypes.ValidateNetworkRequest(r, true); err != nil {
		return nil, err
	}
	return importPlan(i.db, r, i.vlanMembers)
}

// importPlan returns the rows a request writes, and an error when db does not
// hold them already or the planner refuses the request.
func importPlan(db vlanChangeDB, r *swtypes.NetworkRequest, members *networkVLANMembers) (vlanChangeDB, error) {
	desired, err := importDesired(db, r, members)
	if err != nil {
		return nil, err
	}
	return desired, importUnchanged(db, desired)
}

func importDesired(db vlanChangeDB, r *swtypes.NetworkRequest, members *networkVLANMembers) (vlanChangeDB, error) {
	var desired vlanChangeDB
	if r.Kind == networkKindVLAN {
		p, err := decodeNetworkVLAN(r)
		if err != nil {
			return nil, err
		}
		if err := members.check(p); err != nil {
			return nil, err
		}
		desired = p.desired
	} else {
		p, err := planNetworkResource(db, r)
		if err != nil {
			return nil, err
		}
		desired = p.Desired
	}
	return desired, validateNetworkFields(r.Kind, desired)
}

// RequestRows returns the rows that the request of a SwitchConfig entry
// declares, on a switch with the CONFIG_DB snapshot db. For a host request they
// are the whole tables after it: rows that are not in them are removed. It does
// not compare them with db.
func RequestRows(db map[string]map[string]string, r *swtypes.NetworkRequest) (map[string]map[string]string, error) {
	if !swtypes.HostKind(r.Kind) {
		return importDesired(db, r, newNetworkVLANMembers(db))
	}
	var q host.Request
	if err := json.Unmarshal(r.Spec, &q); err != nil {
		return nil, errors.New("the host request cannot be read")
	}
	tables, err := host.DeclaredTables(hostDatabase(db), q)
	if err != nil {
		return nil, err
	}
	out := vlanChangeDB{}
	for table, rows := range tables {
		for key, fields := range rows {
			out[table+"|"+key] = fields
		}
	}
	return out, nil
}

// importUnchanged returns an error that names what desired would write.
func importUnchanged(db, desired vlanChangeDB) error {
	if networkSubset(db, desired) {
		return nil
	}
	const most = 6
	var changes []string
	for _, key := range slices.SortedFunc(maps.Keys(desired), importCompare) {
		var fields []string
		for _, f := range slices.Sorted(maps.Keys(desired[key])) {
			if v, ok := db[key][f]; !ok || v != desired[key][f] {
				fields = append(fields, f)
			}
		}
		if len(fields) > 0 {
			changes = append(changes, key+" ("+strings.Join(fields, ", ")+")")
		}
	}
	more := ""
	if len(changes) > most {
		more = fmt.Sprintf(" and %d more rows", len(changes)-most)
		changes = changes[:most]
	}
	return fmt.Errorf("it would write %s%s", strings.Join(changes, ", "), more)
}

// importSpec returns the spec without the fields that the switch cannot know.
func importSpec(spec any) json.RawMessage {
	raw, err := json.Marshal(spec)
	if err != nil {
		panic(err) // typed specs: cannot fail
	}
	m := map[string]json.RawMessage{}
	if err := json.Unmarshal(raw, &m); err != nil {
		panic(err)
	}
	for _, f := range []string{"switchRef", "managementPolicy", "peerSwitchRef", "handle"} {
		delete(m, f)
	}
	if raw, err = json.Marshal(m); err != nil {
		panic(err)
	}
	return raw
}

// full returns an error when no further object of the kind fits.
func (i *importer) full(kind string) error {
	if n := importLimits[kind]; n > 0 && i.count[kind] >= n {
		return fmt.Errorf("one SwitchConfig holds at most %d of them", n)
	}
	return nil
}

// accept reports an object that writes exactly rows.
func (i *importer) accept(kind, target string, spec any, rows vlanChangeDB) {
	o := switchcommand.ImportObject{Kind: kind, Spec: importSpec(spec)}
	for _, key := range slices.SortedFunc(maps.Keys(rows), importCompare) {
		for _, f := range slices.Sorted(maps.Keys(rows[key])) {
			importSet(i.covered, key, f, "covered")
		}
		o.Rows = append(o.Rows, switchcommand.ImportRow{Key: key, Fields: slices.Sorted(maps.Keys(rows[key]))})
	}
	i.count[kind]++
	i.accepted[kind+"|"+target] = true
	i.report.Objects = append(i.report.Objects, o)
}

func importSet(db vlanChangeDB, key, field, value string) {
	if db[key] == nil {
		db[key] = map[string]string{}
	}
	db[key][field] = value
}

// refuse records why the rows, as far as kind could hold them, are not in an
// object. The first reason for a field stays.
func (i *importer) refuse(kind, target string, err error, keys ...string) {
	reason := fmt.Sprintf("no Switch%s for %s: %v", importKindName(kind), target, err)
	// The reason goes with each of the rows, and can name a value of another.
	for _, key := range keys {
		if importNames(reason, importRowValues(i.db[key], i.keyParts())) {
			reason = importHidden
			break
		}
	}
	for _, key := range keys {
		table, _, _ := strings.Cut(key, "|")
		allowed, holds := networkKindFields[kind][table]
		if !holds {
			continue
		}
		for f := range i.db[key] {
			if allowed != "" && !slices.Contains(strings.Fields(allowed), f) {
				continue
			}
			if _, ok := i.why[key][f]; !ok {
				importSet(i.why, key, f, reason)
			}
		}
	}
}

// importKindName is the API kind without the prefix Switch.
func importKindName(kind string) string {
	if kind == "Port" {
		return "Interface"
	}
	return kind
}

// object reports an object if it describes the switch exactly, and records
// the reason for its rows if not.
func (i *importer) object(kind, target string, spec any, keys ...string) bool {
	return i.objectAs(kind, target, spec, spec, keys...)
}

// objectAs is object for a request that holds more than the spec.
func (i *importer) objectAs(kind, target string, spec, request any, keys ...string) bool {
	err := i.full(kind)
	if err == nil {
		var rows vlanChangeDB
		if rows, err = i.plan(kind, target, request); err == nil {
			i.accept(kind, target, spec, rows)
			return true
		}
	}
	i.refuse(kind, target, err, keys...)
	return false
}

// importPart is a part of an object that can be left out without changing
// what the rest of the object means.
type importPart struct {
	keys []string
	set  func(on bool)
}

// parts reports an object with as many of its parts as describe the switch
// exactly; min are needed. Each part that does not is refused by itself, so
// that one of them does not hide the others.
func (i *importer) parts(kind, target string, spec any, minimum int, parts []importPart, keys ...string) {
	if len(parts) < minimum {
		return
	}
	if i.full(kind) == nil {
		if rows, err := i.plan(kind, target, spec); err == nil {
			i.accept(kind, target, spec, rows)
			return
		}
	}
	for _, p := range parts {
		p.set(false)
	}
	var good []importPart
	for _, p := range parts {
		p.set(true)
		_, err := i.plan(kind, target, spec)
		p.set(false)
		if err != nil {
			i.refuse(kind, target, err, p.keys...)
			continue
		}
		good = append(good, p)
	}
	if len(good) < minimum {
		return
	}
	for _, p := range good {
		p.set(true)
		keys = append(keys, p.keys...)
	}
	i.object(kind, target, spec, keys...)
}

func importUint32(s string) *uint32 {
	n, err := strconv.ParseUint(s, 10, 32)
	if err != nil {
		return nil
	}
	v := uint32(n)
	return &v
}

// importUint64 returns the number in a field, nil without one. A field that
// is no number stays out of the spec, so it is reported as a gap.
func importUint64(row map[string]string, field string) *uint64 {
	n, err := strconv.ParseUint(row[field], 10, 64)
	if err != nil {
		return nil
	}
	return &n
}

func importValue(p *uint32) uint32 {
	if p == nil {
		return 0
	}
	return *p
}

func importAdminState(s string) api.AdminState {
	switch s {
	case "up":
		return api.AdminStateUp
	case "down":
		return api.AdminStateDown
	}
	return ""
}

// importRequire returns an error that names the fields a row lacks.
func importRequire(row map[string]string, key string, fields ...string) error {
	var missing []string
	for _, f := range fields {
		if row[f] == "" {
			missing = append(missing, f)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	return fmt.Errorf("%s has no %s, which the object would add", key, strings.Join(missing, ", "))
}

func importList(value string) []string {
	if value == "" {
		return nil
	}
	return strings.Split(value, ",")
}

func importStrings[T ~string](values []string) []T {
	out := make([]T, 0, len(values))
	for _, v := range values {
		out = append(out, T(v))
	}
	return out
}

// system imports the settings of a SwitchSystem. It holds any of them, and they
// share no row, so each is verified alone.
func (i *importer) system() {
	db := hostDatabase(i.db)
	spec := &api.SwitchSystemSpec{}
	rows, communitySet := vlanChangeDB{}, false
	if len(db["NTP"]) > 0 || len(db["NTP_SERVER"]) > 0 {
		s := &host.NTP{Servers: slices.SortedFunc(maps.Keys(db["NTP_SERVER"]), importCompare), MakeStep: i.host.MakeStep}
		if s.Servers == nil {
			s.Servers = []string{}
		}
		err := i.host.MakeStepErr
		if err != nil {
			err = fmt.Errorf("whether chronyd may step the clock is not known: %w", err)
		} else {
			err = i.systemUnchanged(db, host.System{NTP: s})
		}
		if err != nil {
			i.refuseHost("SwitchSystem (ntp)", err, "NTP|", "NTP_SERVER|")
		} else {
			spec.NTP = &api.SystemNTP{Servers: s.Servers, AdminState: "enabled", DHCP: "enabled", ServerRole: "disabled", SourceInterface: "eth0"}
			if m := i.host.MakeStep; m != nil {
				spec.NTP.MakeStep = &api.NTPMakeStep{ThresholdSeconds: m.ThresholdSeconds, Limit: m.Limit}
			}
			for _, f := range []string{"admin_state", "dhcp", "server_role", "src_intf", "vrf", "authentication"} {
				importSet(rows, "NTP|global", f, "")
			}
			for server := range db["NTP_SERVER"] {
				rows["NTP_SERVER|"+server] = map[string]string{"NULL": ""}
			}
		}
	}
	if len(db["SNMP"]) > 0 || len(db["SNMP_COMMUNITY"]) > 0 || len(db["SNMP_USER"]) > 0 {
		s, err := importSNMP(db)
		if err == nil {
			err = i.systemUnchanged(db, host.System{SNMP: s})
		}
		if err != nil {
			i.refuseHost("SwitchSystem (snmp)", err, "SNMP|", "SNMP_COMMUNITY|", "SNMP_USER|")
		} else {
			spec.SNMP = &api.SystemSNMP{Location: s.Location, Contact: s.Contact}
			communitySet = s.Community != ""
			importSet(rows, "SNMP|LOCATION", "Location", "")
			for f := range db["SNMP"]["CONTACT"] {
				importSet(rows, "SNMP|CONTACT", f, "")
			}
			for name := range db["SNMP_COMMUNITY"] {
				importSet(rows, "SNMP_COMMUNITY|"+name, "TYPE", "")
			}
		}
	}
	i.systemServices(db, spec, rows)
	if len(rows) == 0 {
		return
	}
	i.accept("System", "system", spec, rows)
	o := &i.report.Objects[len(i.report.Objects)-1]
	o.SNMPCommunity = communitySet
	for n := range o.Rows {
		r := &o.Rows[n]
		switch {
		case strings.HasPrefix(r.Key, "SNMP_COMMUNITY|"):
			r.Key = "SNMP_COMMUNITY|" + importWithheld
		case r.Key == "SNMP|CONTACT":
			r.Fields = []string{importWithheld}
		}
	}
}

// systemServices imports the syslog servers, the DNS servers and the time zone.
func (i *importer) systemServices(db host.Database, spec *api.SwitchSystemSpec, rows vlanChangeDB) {
	take := func(table string) {
		for row, fields := range db[table] {
			for f := range fields {
				importSet(rows, table+"|"+row, f, "")
			}
		}
	}
	if len(db["SYSLOG_SERVER"]) > 0 {
		want, out := &host.Syslog{}, &api.SystemSyslog{}
		for _, a := range slices.SortedFunc(maps.Keys(db["SYSLOG_SERVER"]), importCompare) {
			row := db["SYSLOG_SERVER"][a]
			port, _ := strconv.Atoi(row["port"])
			want.Servers = append(want.Servers, host.SyslogServer{Address: a, Port: port, Protocol: row["protocol"], Severity: row["severity"]})
			out.Servers = append(out.Servers, api.SystemSyslogServer{Address: a, Port: int32(port), Protocol: row["protocol"], Severity: row["severity"]})
		}
		if err := i.systemUnchanged(db, host.System{Syslog: want}); err != nil {
			i.refuseHost("SwitchSystem (syslog)", err, "SYSLOG_SERVER|")
		} else {
			spec.Syslog = out
			take("SYSLOG_SERVER")
		}
	}
	if len(db["DNS_NAMESERVER"]) > 0 {
		servers := slices.SortedFunc(maps.Keys(db["DNS_NAMESERVER"]), importCompare)
		if err := i.systemUnchanged(db, host.System{DNS: &host.DNS{Servers: servers}}); err != nil {
			i.refuseHost("SwitchSystem (dns)", err, "DNS_NAMESERVER|")
		} else {
			spec.DNS = &api.SystemDNS{Servers: servers}
			take("DNS_NAMESERVER")
		}
	}
	const metadata = "DEVICE_METADATA|localhost"
	switch zone := db["DEVICE_METADATA"]["localhost"]["timezone"]; zone {
	case "":
	case "UTC":
		importSet(i.why, metadata, "timezone", importImageZone)
	default:
		if err := i.systemUnchanged(db, host.System{TimeZone: zone}); err != nil {
			importSet(i.why, metadata, "timezone", fmt.Sprintf("no SwitchSystem (timeZone): %v", err))
		} else {
			spec.TimeZone = zone
			importSet(rows, metadata, "timezone", "")
		}
	}
}

const importWithheld = "(withheld)"

// importSNMP reads the SNMP settings. Its errors name no user, community or
// password.
func importSNMP(db host.Database) (*host.SNMP, error) {
	if n := len(db["SNMP_USER"]); n > 0 {
		return nil, fmt.Errorf("the switch has SNMPv3 users (%d); their names and passwords are not reported. Write spec.snmp yourself, with every user, the community if there is one, location and contact exactly as on the switch", n)
	}
	if n := len(db["SNMP_COMMUNITY"]); n > 1 {
		return nil, fmt.Errorf("the switch has %d SNMP communities, a SwitchSystem holds one", n)
	}
	out := &host.SNMP{Location: db["SNMP"]["LOCATION"]["Location"]}
	contact := db["SNMP"]["CONTACT"]
	if len(contact) > 1 {
		return nil, errors.New("SNMP|CONTACT has more than one field")
	}
	for name, value := range contact {
		// SONiC stores the first word of the contact as the field's name.
		out.Contact = name + " " + value
		if value == "" {
			out.Contact = name
		}
	}
	for name := range db["SNMP_COMMUNITY"] {
		out.Community = host.Credential(name)
	}
	return out, nil
}

// systemUnchanged returns nil when s is what db holds and the switch would
// accept it.
func (i *importer) systemUnchanged(db host.Database, s host.System) error {
	if err := host.SystemUnchanged(db, s); err != nil {
		return err
	}
	return i.hostAccepts(host.Request{Kind: "System", System: &s})
}

func (i *importer) hostAccepts(q host.Request) error {
	if i.host.Accepts == nil {
		return nil
	}
	return i.host.Accepts(q)
}

// refuseHost is refuse for host settings, whose rows no planner names.
func (i *importer) refuseHost(what string, err error, prefixes ...string) {
	for key, row := range i.db {
		if !slices.ContainsFunc(prefixes, func(p string) bool { return strings.HasPrefix(key, p) }) {
			continue
		}
		for f := range row {
			importSet(i.why, key, f, fmt.Sprintf("no %s: %v", what, err))
		}
	}
}

func (i *importer) management() {
	db := hostDatabase(i.db)
	m := host.ImportManagement(db)
	if len(m.Addresses) == 0 {
		return
	}
	err := host.ManagementUnchanged(db, m)
	if err == nil {
		err = i.hostAccepts(host.Request{Kind: "Management", Management: &m})
	}
	if err != nil {
		i.refuseHost("SwitchManagement", err, "MGMT_INTERFACE|eth0|")
		return
	}
	spec, rows := &api.SwitchManagementSpec{Interface: m.Interface}, vlanChangeDB{}
	for _, a := range m.Addresses {
		spec.Addresses = append(spec.Addresses, api.ManagementAddress{Prefix: api.NetworkInterfaceAddress(a.Prefix), Gateway: api.NetworkIP(a.Gateway)})
		rows["MGMT_INTERFACE|eth0|"+a.Prefix] = i.db["MGMT_INTERFACE|eth0|"+a.Prefix]
	}
	i.accept("Management", m.Interface, spec, rows)
}

// importPort is the spec of a Port request without the admin state: a
// SwitchInterface manages that only with an annotation, which acts even with
// managementPolicy Observe.
type importPort struct {
	api.NetworkResourceSpec `json:",inline"`
	NativeName              string  `json:"nativeName"`
	Speed                   *uint32 `json:"speed,omitempty"`
	MTU                     *uint32 `json:"mtu,omitempty"`
	FEC                     string  `json:"fec,omitempty"`
}

func (i *importer) ports() {
	for _, name := range i.rows("PORT") {
		key := "PORT|" + name
		row := i.db[key]
		values := importPort{Speed: importUint32(row["speed"]), MTU: importUint32(row["mtu"]), FEC: row["fec"]}
		s := &importPort{NetworkResourceSpec: importCommon, NativeName: name}
		type field struct {
			name string
			set  func(on bool)
		}
		var fields []field
		if values.Speed != nil {
			fields = append(fields, field{"speed", func(on bool) { s.Speed = importIf(on, values.Speed) }})
		}
		if values.MTU != nil {
			fields = append(fields, field{"mtu", func(on bool) { s.MTU = importIf(on, values.MTU) }})
		}
		if values.FEC != "" {
			fields = append(fields, field{"fec", func(on bool) {
				s.FEC = ""
				if on {
					s.FEC = values.FEC
				}
			}})
		}
		// Each field is adopted by itself, so one that does not fit does not
		// hold back the others.
		var good []field
		for _, f := range fields {
			f.set(true)
			_, err := i.plan("Port", name, s)
			f.set(false)
			if err != nil {
				importSet(i.why, key, f.name, fmt.Sprintf("not in the SwitchInterface for %s: %v", name, err))
				continue
			}
			good = append(good, f)
		}
		if len(good) == 0 {
			continue
		}
		for _, f := range good {
			f.set(true)
		}
		i.object("Port", name, s, key)
	}
}

func importIf[T any](on bool, v *T) *T {
	if on {
		return v
	}
	return nil
}

func (i *importer) portChannels() {
	members := map[string]string{}
	for _, name := range i.rows("PORTCHANNEL") {
		key := "PORTCHANNEL|" + name
		row, keys := i.db[key], []string{key}
		s := &api.SwitchPortChannelSpec{NetworkResourceSpec: importCommon, Name: name, LACPMode: "active", AdminState: importAdminState(row["admin_status"]),
			MTU: importValue(importUint32(row["mtu"])), MinLinks: importValue(importUint32(row["min_links"])), FastRate: row["fast_rate"] == "true"}
		var err error
		for _, m := range i.rows("PORTCHANNEL_MEMBER|" + name) {
			keys = append(keys, key[:len("PORTCHANNEL")]+"_MEMBER|"+name+"|"+m)
			s.Members = append(s.Members, m)
			if other := members[m]; other != "" {
				err = fmt.Errorf("%s is also a member of %s", m, other)
			}
		}
		switch {
		case err != nil:
		case len(s.Members) == 0:
			err = errors.New("it has no members")
		case len(s.Members) > importMaxLAGMembers:
			err = fmt.Errorf("it has %d members, a SwitchConfig holds at most %d per LAG", len(s.Members), importMaxLAGMembers)
		default:
			err = importRequire(row, key, "admin_status", "mtu", "min_links", "fast_rate")
		}
		if err != nil {
			i.refuse("PortChannel", name, err, keys...)
			continue
		}
		if i.object("PortChannel", name, s, keys...) {
			for _, m := range s.Members {
				members[m] = name
			}
		}
	}
}

// vlans imports each VLAN with every member that a SwitchVLAN can hold. The
// policies are Additive and Orphan, so the members that are left out stay.
func (i *importer) vlans() {
	untagged := map[string]string{}
	tagged := map[string][2]int{} // the last VLAN and the ranges per port
	for _, name := range i.rows("VLAN") {
		key := "VLAN|" + name
		s := &api.SwitchVLANSpec{SwitchRef: api.SwitchVLANReference(importCommon.SwitchRef), VLANID: importValue(importUint32(i.db[key]["vlanid"])),
			ManagementPolicy: api.VLANManagementPolicyManage, ReconcilePolicy: api.VLANReconcilePolicyAdditive, DeletionPolicy: api.VLANDeletionPolicyOrphan}
		target := strings.TrimPrefix(name, "Vlan")
		id := int(s.VLANID)
		if name != fmt.Sprintf("Vlan%d", id) {
			i.refuse(networkKindVLAN, name, errors.New("vlanid and the VLAN's name differ"), key)
			for _, m := range i.rows("VLAN_MEMBER|" + name) {
				i.refuse(networkKindVLAN, name, errors.New("vlanid and the VLAN's name differ"), "VLAN_MEMBER|"+name+"|"+m)
			}
			continue
		}
		var members []api.SwitchVLANMember
		for _, port := range i.rows("VLAN_MEMBER|" + name) {
			memberKey := "VLAN_MEMBER|" + name + "|" + port
			m := api.SwitchVLANMember{InterfaceName: port, TaggingMode: i.db[memberKey]["tagging_mode"]}
			ranges := tagged[port]
			if ranges[1] == 0 || ranges[0]+1 != id {
				ranges[1]++
			}
			ranges[0] = id
			s.Members = []api.SwitchVLANMember{m}
			var err error
			switch {
			case strings.HasPrefix(port, "PortChannel") && !i.accepted["PortChannel|"+port]:
				err = fmt.Errorf("%s is not in a SwitchPortChannel, which a member has to be", port)
			case m.TaggingMode == "untagged" && untagged[port] != "":
				err = fmt.Errorf("%s is already untagged in %s", port, untagged[port])
			case m.TaggingMode == "tagged" && ranges[1] > importMaxVLANRanges:
				err = fmt.Errorf("a SwitchConfig holds at most %d ranges of tagged VLANs per port", importMaxVLANRanges)
			default:
				_, err = i.plan(networkKindVLAN, target, s)
			}
			if err != nil {
				i.refuse(networkKindVLAN, name, err, memberKey)
				continue
			}
			if m.TaggingMode == "untagged" {
				untagged[port] = name
			} else {
				tagged[port] = ranges
			}
			members = append(members, m)
		}
		s.Members = members
		i.object(networkKindVLAN, target, s, key)
	}
}

func (i *importer) vrfs() {
	for _, name := range i.rows("VRF") {
		i.object("VRF", name, &api.SwitchVRFSpec{NetworkResourceSpec: importCommon, Name: name}, "VRF|"+name)
	}
}

func importVRF(name string) api.NetworkVRFName {
	if name == "" {
		return "default"
	}
	return api.NetworkVRFName(name)
}

func (i *importer) l3Interfaces() {
	for _, table := range []string{"LOOPBACK_INTERFACE", "INTERFACE", "PORTCHANNEL_INTERFACE", "VLAN_INTERFACE"} {
		addresses := map[string][]string{}
		for _, row := range i.rows(table) {
			name, address, ok := strings.Cut(row, "|")
			addresses[name] = append(addresses[name], nil...)
			if ok {
				addresses[name] = append(addresses[name], address)
			}
		}
		for _, name := range slices.SortedFunc(maps.Keys(addresses), importCompare) {
			key := table + "|" + name
			keys := []string{key}
			for _, a := range addresses[name] {
				keys = append(keys, key+"|"+a)
			}
			var err error
			switch n := len(addresses[name]); {
			case lagL3InterfaceTable(name) != table:
				err = fmt.Errorf("%s is not an interface name that SONiC keeps in %s", name, table)
			case n == 0:
				err = errors.New("it has no address")
			case n > importMaxAddresses:
				err = fmt.Errorf("it has %d addresses, a SwitchL3Interface holds at most %d", n, importMaxAddresses)
			}
			if err != nil {
				i.refuse("L3Interface", name, err, keys...)
				continue
			}
			s := &api.SwitchL3InterfaceSpec{NetworkResourceSpec: importCommon, Name: name, VRF: importVRF(i.db[key]["vrf_name"]), Addresses: importStrings[api.NetworkInterfaceAddress](addresses[name])}
			i.object("L3Interface", name, s, keys...)
		}
	}
}

func (i *importer) staticRoutes() {
	for _, name := range i.rows("STATIC_ROUTE") {
		key := "STATIC_ROUTE|" + name
		vrf, prefix, ok := strings.Cut(name, "|")
		if !ok {
			i.refuse("StaticRoute", name, errors.New("the key has no VRF; the switchlet writes STATIC_ROUTE|default|PREFIX and cannot take over this one"), key)
			continue
		}
		row := i.db[key]
		s := &api.SwitchStaticRouteSpec{NetworkResourceSpec: importCommon, VRF: importVRF(vrf), Prefix: api.NetworkPrefix(prefix)}
		interfaces, distances := strings.Split(row["ifname"], ","), strings.Split(row["distance"], ",")
		for n, address := range importList(row["nexthop"]) {
			h := api.StaticRouteNextHop{Address: api.NetworkIP(address)}
			if n < len(interfaces) {
				h.InterfaceName = interfaces[n]
			}
			if n < len(distances) {
				h.Distance = importValue(importUint32(distances[n]))
			}
			if h.Distance == 0 {
				h.Distance = 1
			}
			s.NextHops = append(s.NextHops, h)
		}
		i.object("StaticRoute", name, s, key)
	}
}

// importPrefixes returns the prefixes that an operator prefix list permits.
func (i *importer) importPrefixes(list string) []string {
	var out []string
	for _, row := range i.rows("PREFIX|" + list) {
		if parts := strings.Split(row, "|"); len(parts) == 3 && parts[2] == "exact" {
			out = append(out, parts[1])
		}
	}
	return out
}

// prefixKeys returns the rows of the operator's prefix lists.
func (i *importer) prefixKeys(lists ...string) []string {
	var out []string
	for _, l := range lists {
		out = append(out, "PREFIX_SET|"+l)
		for _, row := range i.rows("PREFIX|" + l) {
			out = append(out, "PREFIX|"+l+"|"+row)
		}
	}
	return out
}

func (i *importer) bgp() {
	if err := routingUnified(i.db); err != nil {
		// Every BGP row has this reason, whatever else is wrong with it.
		reason := errors.New("the switch does not run the unified FRR mode (DEVICE_METADATA|localhost frr_mgmt_framework_config=true), the only one a SwitchConfig supports; do not change the mode on a running switch")
		for key := range i.db {
			if strings.HasPrefix(key, "DEVICE_METADATA|") {
				continue
			}
			i.refuse("BGP", "this switch", reason, key)
			i.refuse("BGPPeer", "this switch", reason, key)
		}
		return
	}
	for _, vrf := range i.rows("BGP_GLOBALS") {
		key := "BGP_GLOBALS|" + vrf
		row, keys := i.db[key], []string{key}
		for _, n := range i.rows("BGP_GLOBALS_AF_NETWORK|" + vrf) {
			keys = append(keys, "BGP_GLOBALS_AF_NETWORK|"+vrf+"|"+n)
		}
		lists := []string{routingExportName(vrf, "ipv4_unicast"), routingExportName(vrf, "ipv6_unicast")}
		keys = append(keys, i.prefixKeys(lists...)...)
		s := &api.SwitchBGPSpec{NetworkResourceSpec: importCommon, VRF: api.NetworkVRFName(vrf), LocalASN: importValue(importUint32(row["local_asn"])), RouterID: row["router_id"]}
		for _, l := range lists {
			s.Prefixes = append(s.Prefixes, importStrings[api.NetworkPrefix](i.importPrefixes(l))...)
		}
		err := importRequire(row, key, "local_asn", "router_id")
		if len(s.Prefixes) > importMaxPrefixes {
			err = fmt.Errorf("it advertises %d prefixes, a SwitchBGP holds at most %d", len(s.Prefixes), importMaxPrefixes)
		}
		if err != nil {
			i.refuse("BGP", vrf, err, keys...)
			continue
		}
		i.object("BGP", vrf, s, keys...)
	}
}

func (i *importer) bgpPeers() {
	if routingUnified(i.db) != nil {
		return
	}
	for _, name := range i.rows("BGP_NEIGHBOR") {
		key := "BGP_NEIGHBOR|" + name
		vrf, address, ok := strings.Cut(name, "|")
		if !ok {
			i.refuse("BGPPeer", name, errors.New("the key has no VRF"), key)
			continue
		}
		row, keys := i.db[key], []string{key}
		s := &api.SwitchBGPPeerSpec{NetworkResourceSpec: importCommon, VRF: api.NetworkVRFName(vrf), Address: api.NetworkIP(address), RemoteASN: importValue(importUint32(row["asn"])),
			LocalAddress: api.NetworkIP(row["local_addr"]), AdminState: importAdminState(row["admin_status"])}
		if on := row[bgpBFDField]; on == bgpBFDOn || on == bgpBFDOff {
			s.BFD = &api.BGPPeerBFD{Enabled: on == bgpBFDOn}
		}
		err := importRequire(row, key, "asn", "admin_status")
		for _, f := range []struct{ af, name string }{{"ipv4_unicast", "ipv4Unicast"}, {"ipv6_unicast", "ipv6Unicast"}} {
			afKey := "BGP_NEIGHBOR_AF|" + name + "|" + f.af
			af := i.db[afKey]
			if af == nil {
				continue
			}
			keys = append(keys, afKey)
			if af["admin_status"] == "down" {
				continue
			}
			s.AddressFamilies = append(s.AddressFamilies, f.name)
			limit := importValue(importUint32(af["max_prefix_limit"]))
			switch {
			case limit == 0:
				err = cmp.Or(err, importRequire(af, afKey, "max_prefix_limit"), fmt.Errorf("%s has a max_prefix_limit that is no number", afKey))
			case s.MaxPrefixes != 0 && s.MaxPrefixes != limit:
				err = cmp.Or(err, errors.New("its address families have different values of max_prefix_limit, a SwitchBGPPeer has one"))
			}
			s.MaxPrefixes = limit
			list := routingImportName(vrf, address, f.af)
			s.ImportPrefixes = append(s.ImportPrefixes, importStrings[api.NetworkPrefix](i.importPrefixes(list))...)
			if i.db["PREFIX_SET|"+list] != nil {
				keys = append(keys, i.prefixKeys(list)...)
			}
		}
		switch {
		case err != nil:
		case !i.accepted["BGP|"+vrf]:
			err = fmt.Errorf("there is no SwitchBGP for the VRF %s", vrf)
		case len(s.AddressFamilies) == 0:
			err = errors.New("no unicast address family is active")
		case len(s.ImportPrefixes) > importMaxPrefixes:
			err = fmt.Errorf("it imports %d prefixes, a SwitchBGPPeer holds at most %d", len(s.ImportPrefixes), importMaxPrefixes)
		}
		if err != nil {
			i.refuse("BGPPeer", name, err, keys...)
			continue
		}
		if i.object("BGPPeer", name, s, keys...) {
			i.bgpPeerSpecs[name] = s
		}
	}
}

func (i *importer) vxlanTunnels() {
	for _, name := range i.rows("VXLAN_TUNNEL") {
		keys, nvo := []string{"VXLAN_TUNNEL|" + name}, ""
		for _, n := range i.rows("VXLAN_EVPN_NVO") {
			if i.db["VXLAN_EVPN_NVO|"+n]["source_vtep"] == name {
				keys, nvo = append(keys, "VXLAN_EVPN_NVO|"+n), n
			}
		}
		if nvo == "" {
			i.refuse("VXLANTunnel", name, errors.New("no VXLAN_EVPN_NVO row names the tunnel, which the object would add"), keys...)
			continue
		}
		s := &api.SwitchVXLANTunnelSpec{NetworkResourceSpec: importCommon, Name: api.RedundancyName(name), SourceAddress: api.RedundancyIPv4(i.db[keys[0]]["src_ip"]), EVPNNVO: api.RedundancyName(nvo)}
		if i.object("VXLANTunnel", name, s, keys...) {
			i.evpnEntries++
		}
	}
}

func (i *importer) vlanVNIs() {
	for _, name := range i.rows("VXLAN_TUNNEL_MAP") {
		key := "VXLAN_TUNNEL_MAP|" + name
		tunnel, _, _ := strings.Cut(name, "|")
		vni := i.db[key]["vni"]
		s := &api.SwitchVLANVNISpec{NetworkResourceSpec: importCommon, Tunnel: api.RedundancyName(tunnel), VNI: importValue(importUint32(vni)),
			VLANID: importValue(importUint32(strings.TrimPrefix(i.db[key]["vlan"], "Vlan")))}
		vniKey := "BGP_GLOBALS_EVPN_VNI|default|" + evpnAF + "|" + vni
		keys := []string{key, vniKey}
		s.RouteDistinguisher = api.RouteIdentifier(i.db[vniKey]["route-distinguisher"])
		rts := "BGP_GLOBALS_EVPN_VNI_RT|default|" + evpnAF + "|" + vni
		for _, rt := range i.rows(rts) {
			rtKey := rts + "|" + rt
			keys = append(keys, rtKey)
			direction := i.db[rtKey]["route-target-type"]
			if direction == "import" || direction == "both" {
				s.ImportRouteTargets = append(s.ImportRouteTargets, api.RouteIdentifier(rt))
			}
			if direction == "export" || direction == "both" {
				s.ExportRouteTargets = append(s.ExportRouteTargets, api.RouteIdentifier(rt))
			}
		}
		target := fmt.Sprintf("%s/%d", tunnel, s.VLANID)
		var err error
		switch {
		case !i.accepted["VXLANTunnel|"+tunnel]:
			err = fmt.Errorf("there is no SwitchVXLANTunnel for %s", tunnel)
		case s.RouteDistinguisher == "":
			err = errors.New("the VNI has no route distinguisher")
		case len(s.ImportRouteTargets) == 0 || len(s.ExportRouteTargets) == 0:
			err = errors.New("the VNI needs at least one import and one export route target")
		case len(s.ImportRouteTargets) > importMaxRouteTargets || len(s.ExportRouteTargets) > importMaxRouteTargets:
			err = fmt.Errorf("a SwitchConfig holds at most %d import and %d export route targets per VNI", importMaxRouteTargets, importMaxRouteTargets)
		}
		if err != nil {
			i.refuse("VLANVNI", target, err, keys...)
			continue
		}
		if i.object("VLANVNI", target, s, keys...) {
			i.mappings = append(i.mappings, swtypes.EVPNMappingSnapshot{Name: switchcommand.ImportMappingRef(s.VLANID), UID: swtypes.SwitchletOwnerID("VLANVNI", target), Generation: 1,
				Tunnel: tunnel, VLANID: s.VLANID, VNI: s.VNI, RouteDistinguisher: string(s.RouteDistinguisher),
				ImportRouteTargets: importPlain(s.ImportRouteTargets), ExportRouteTargets: importPlain(s.ExportRouteTargets)})
		}
	}
	slices.SortFunc(i.mappings, func(a, b swtypes.EVPNMappingSnapshot) int { return cmp.Compare(a.VLANID, b.VLANID) })
}

func importPlain(rts []api.RouteIdentifier) []string {
	out := make([]string, 0, len(rts))
	for _, rt := range rts {
		out = append(out, string(rt))
	}
	slices.Sort(out)
	return out
}

func importMappingRefs(mappings []swtypes.EVPNMappingSnapshot) []api.NetworkSwitchReference {
	out := make([]api.NetworkSwitchReference, 0, len(mappings))
	for _, m := range mappings {
		out = append(out, api.NetworkSwitchReference{Name: m.Name})
	}
	return out
}

// importEVPN and importEVPNPeer are the requests as the switchlet sends
// them: the mappings go with the references.
type importEVPN struct {
	api.SwitchEVPNSpec `json:",inline"`
	Mappings           []swtypes.EVPNMappingSnapshot `json:"mappings,omitempty"`
}

type importEVPNPeer struct {
	api.SwitchEVPNPeerSpec `json:",inline"`
	Mappings               []swtypes.EVPNMappingSnapshot `json:"mappings,omitempty"`
}

func (i *importer) evpn() {
	row := i.db[evpnGlobalKey]
	if row == nil {
		return
	}
	s := &importEVPN{Mappings: i.mappings, SwitchEVPNSpec: api.SwitchEVPNSpec{NetworkResourceSpec: importCommon, AdminState: api.AdminStateDown, MappingRefs: importMappingRefs(i.mappings)}}
	if row["advertise-all-vni"] == "true" {
		s.AdminState = api.AdminStateUp
	}
	var err error
	switch {
	case len(i.mappings) == 0:
		err = errors.New("there is no SwitchVLANVNI that it could advertise")
	case len(i.mappings) != len(i.rows("VXLAN_TUNNEL_MAP")):
		err = errors.New("the switch advertises every VNI, and one of them is not in a SwitchVLANVNI")
	}
	if err != nil {
		i.refuse("EVPN", "default", err, evpnGlobalKey)
		return
	}
	s.Tunnel = api.RedundancyName(i.mappings[0].Tunnel)
	if i.objectAs("EVPN", "default", &s.SwitchEVPNSpec, s, evpnGlobalKey) {
		i.evpnEntries++
	}
}

func (i *importer) evpnPeers() {
	for _, name := range i.rows("BGP_NEIGHBOR_AF") {
		rest, ok := strings.CutSuffix(name, "|"+evpnAF)
		if !ok {
			continue
		}
		vrf, address, _ := strings.Cut(rest, "|")
		key := "BGP_NEIGHBOR_AF|" + name
		row, keys := i.db[key], []string{key}
		for _, m := range []string{row["route_map_in@"], row["route_map_out@"]} {
			if m == "" {
				continue
			}
			keys = append(keys, "EXTENDED_COMMUNITY_SET|"+m)
			for _, seq := range i.rows("ROUTE_MAP|" + m) {
				keys = append(keys, "ROUTE_MAP|"+m+"|"+seq)
			}
		}
		target := "default/" + address
		s, err := i.evpnPeer(vrf, address, row)
		if err == nil && i.evpnEntries >= swtypes.MaxEVPNSingleEntries {
			err = fmt.Errorf("the switchlet applies at most %d EVPN entries (the tunnel, its advertisement and the peers)", swtypes.MaxEVPNSingleEntries)
		}
		if err != nil {
			i.refuse("EVPNPeer", target, err, keys...)
			continue
		}
		if i.objectAs("EVPNPeer", target, &s.SwitchEVPNPeerSpec, s, keys...) {
			i.evpnEntries++
		}
	}
}

func (i *importer) evpnPeer(vrf, address string, row map[string]string) (*importEVPNPeer, error) {
	peer := i.bgpPeerSpecs[vrf+"|"+address]
	switch {
	case vrf != "default":
		return nil, errors.New("only the default VRF is supported")
	case i.count["VXLANTunnel"] == 0:
		return nil, errors.New("there is no SwitchVXLANTunnel")
	case peer == nil:
		return nil, fmt.Errorf("there is no SwitchBGPPeer for %s", address)
	}
	policy, err := evpnConfiguredPeerPolicy(i.db, address)
	if err != nil {
		return nil, fmt.Errorf("its import and export policy is not one the switchlet writes: %w", err)
	}
	s := &importEVPNPeer{SwitchEVPNPeerSpec: api.SwitchEVPNPeerSpec{NetworkResourceSpec: importCommon, Role: "Leaf", VRF: "default", Address: peer.Address,
		RemoteASN: peer.RemoteASN, LocalAddress: peer.LocalAddress, AdminState: importAdminState(row["admin_status"])}}
	if policy.Transit {
		s.Role = "Transit"
		s.ImportRouteTargets, s.ExportRouteTargets = importStrings[api.RouteIdentifier](policy.Import), importStrings[api.RouteIdentifier](policy.Export)
		return s, nil
	}
	for _, m := range i.mappings {
		if slices.ContainsFunc(m.ImportRouteTargets, func(rt string) bool { return slices.Contains(policy.Import, rt) }) ||
			slices.ContainsFunc(m.ExportRouteTargets, func(rt string) bool { return slices.Contains(policy.Export, rt) }) {
			s.Mappings = append(s.Mappings, m)
		}
	}
	if len(s.Mappings) == 0 {
		return nil, errors.New("its route targets belong to no SwitchVLANVNI")
	}
	s.MappingRefs = importMappingRefs(s.Mappings)
	return s, nil
}

func (i *importer) dhcpRelays() {
	const v4Legacy, v4Native, v6 = "dhcp_servers@", "dhcpv4_servers@", "dhcpv6_servers@"
	native := i.db["DEVICE_METADATA|localhost"]["has_sonic_dhcpv4_relay"] == "True"
	for _, vlan := range i.rows("VLAN") {
		v4Key, v4Field, otherKey, otherField := "VLAN|"+vlan, v4Legacy, "DHCPV4_RELAY|"+vlan, v4Native
		if native {
			v4Key, v4Field, otherKey, otherField = otherKey, otherField, v4Key, v4Field
		}
		if i.db[otherKey][otherField] != "" {
			importSet(i.why, otherKey, otherField, "the DHCPv4 relay that runs on this switch does not read it")
		}
		v6Key := "DHCP_RELAY|" + vlan
		servers4, servers6 := importList(i.db[v4Key][v4Field]), importList(i.db[v6Key][v6])
		if len(servers4)+len(servers6) == 0 {
			continue
		}
		id := strings.TrimPrefix(vlan, "Vlan")
		s := &api.SwitchDHCPRelaySpec{NetworkResourceSpec: importCommon, VLANID: importValue(importUint32(id)), VRF: importVRF(i.db["VLAN_INTERFACE|"+vlan]["vrf_name"])}
		var parts []importPart
		add := func(key string, servers []string, field *[]string) {
			if len(servers) == 0 {
				return
			}
			if len(servers) > importMaxRelayServers {
				i.refuse("DHCPRelay", vlan, fmt.Errorf("it has %d servers of one family, a SwitchDHCPRelay holds at most %d", len(servers), importMaxRelayServers), key)
				return
			}
			*field = servers
			parts = append(parts, importPart{keys: []string{key}, set: func(on bool) {
				*field = nil
				if on {
					*field = servers
				}
			}})
		}
		add(v4Key, servers4, &s.IPv4Servers)
		add(v6Key, servers6, &s.IPv6Servers)
		if s.VRF != "default" && !i.accepted["L3Interface|"+vlan] {
			i.refuse("DHCPRelay", vlan, fmt.Errorf("a relay in the VRF %s needs a SwitchL3Interface for %s, and there is none", s.VRF, vlan), v4Key, v6Key)
			continue
		}
		i.parts("DHCPRelay", id, s, 1, parts)
	}
}

func (i *importer) mlag() {
	for _, id := range i.rows("MCLAG_DOMAIN") {
		key := "MCLAG_DOMAIN|" + id
		row, keys := i.db[key], []string{key}
		s := &api.SwitchMLAGSpec{NetworkResourceSpec: importCommon, DomainID: importValue(importUint32(id)), PeerSwitchRef: api.NetworkSwitchReference{Name: "peer"},
			LocalAddress: api.RedundancyIPv4(row["source_ip"]), PeerAddress: api.RedundancyIPv4(row["peer_ip"]), PeerLink: api.MLAGPortChannel(row["peer_link"]),
			KeepaliveInterval: importValue(importUint32(row["keepalive_interval"])), SessionTimeout: importValue(importUint32(row["session_timeout"]))}
		for _, m := range i.rows("MCLAG_INTERFACE|" + id) {
			keys = append(keys, "MCLAG_INTERFACE|"+id+"|"+m)
			s.Members = append(s.Members, api.MLAGPortChannel(m))
		}
		err := importRequire(row, key, "source_ip", "peer_ip", "peer_link", "keepalive_interval", "session_timeout")
		if err == nil && len(s.Members) == 0 {
			err = errors.New("it has no members")
		}
		if err == nil {
			// The planner leaves the dependencies to the preflight.
			lags := mlagSpec{DomainID: s.DomainID, LocalAddress: string(s.LocalAddress), PeerAddress: string(s.PeerAddress), PeerLink: string(s.PeerLink)}
			for _, m := range s.Members {
				lags.Members = append(lags.Members, string(m))
			}
			err = mlagDependencies(i.db, lags)
		}
		if err != nil {
			i.refuse("MLAG", id, err, keys...)
			continue
		}
		i.object("MLAG", id, s, keys...)
	}
}

func (i *importer) aclPolicies() {
	for _, name := range i.rows("ACL_TABLE") {
		keys := []string{"ACL_TABLE|" + name}
		for _, rule := range i.rows("ACL_RULE|" + name) {
			keys = append(keys, "ACL_RULE|"+name+"|"+rule)
		}
		s, _, err := aclExistingPolicySpec(i.db, name)
		if err != nil {
			i.refuse("ACLPolicy", name, fmt.Errorf("%w; a SwitchACLPolicy is an L3 or L3V6 ingress table whose last rule is DEFAULT", err), keys...)
			continue
		}
		spec := &api.SwitchACLPolicySpec{NetworkResourceSpec: importCommon, Name: api.TrafficPolicyName(s.Name), Family: s.Family, DefaultAction: api.ACLAction(s.DefaultAction), Rules: []api.ACLRule{}}
		for _, r := range s.Rules {
			spec.Rules = append(spec.Rules, api.ACLRule{Name: api.TrafficPolicyName(r.Name), Priority: r.Priority, Action: api.ACLAction(r.Action), Source: api.NetworkPrefix(r.Source),
				Destination: api.NetworkPrefix(r.Destination), Protocol: r.Protocol, SourcePort: r.SourcePort, DestinationPort: r.DestinationPort})
		}
		slices.SortFunc(spec.Rules, func(a, b api.ACLRule) int {
			return cmp.Or(cmp.Compare(b.Priority, a.Priority), cmp.Compare(a.Name, b.Name))
		})
		i.object("ACLPolicy", name, spec, keys...)
	}
}

func (i *importer) aclBindings() {
	for _, name := range i.rows("ACL_TABLE") {
		key := "ACL_TABLE|" + name
		ports := aclPorts(i.db[key]["ports@"])
		if len(ports) == 0 {
			continue
		}
		if !i.accepted["ACLPolicy|"+name] {
			i.refuse("ACLBinding", name, fmt.Errorf("there is no SwitchACLPolicy for %s", name), key)
			continue
		}
		i.object("ACLBinding", name, &api.SwitchACLBindingSpec{NetworkResourceSpec: importCommon, Policy: api.TrafficPolicyName(name), Interfaces: ports}, key)
	}
}

func (i *importer) qosMaps() {
	names := map[string]string{}
	for _, typ := range []string{"DSCPToTC", "Dot1pToTC", "TCToQueue", "TCToPriorityGroup"} {
		table := qosMapKinds[typ].table
		for _, name := range i.rows(table) {
			key := table + "|" + name
			if other := names[name]; other != "" {
				i.refuse("QoSMap", name, fmt.Errorf("the name is also used by a %s map, and a SwitchConfig holds one map per name", other), key)
				continue
			}
			s := &api.SwitchQoSMapSpec{NetworkResourceSpec: importCommon, Name: api.QoSPolicyName(name), Type: typ}
			var err error
			for _, from := range slices.SortedFunc(maps.Keys(i.db[key]), importCompare) {
				f, t := importUint32(from), importUint32(i.db[key][from])
				if f == nil || t == nil {
					err = fmt.Errorf("the entry %q is not a pair of numbers", from)
					break
				}
				s.Entries = append(s.Entries, api.QoSMapEntry{From: *f, To: *t})
			}
			if err != nil {
				i.refuse("QoSMap", name, err, key)
				continue
			}
			if i.object("QoSMap", typ+"/"+name, s, key) {
				names[name] = typ
			}
		}
	}
}

func (i *importer) schedulers() {
	for _, name := range i.rows("SCHEDULER") {
		key := "SCHEDULER|" + name
		row := i.db[key]
		s := &api.SwitchSchedulerSpec{NetworkResourceSpec: importCommon, Name: api.QoSPolicyName(name), Algorithm: row["type"], Weight: importUint32(row["weight"]),
			MeterType:     map[string]string{"bytes": "Bytes", "packets": "Packets"}[row["meter_type"]],
			CommittedRate: importUint64(row, "cir"), PeakRate: importUint64(row, "pir"), CommittedBurst: importUint64(row, "cbs"), PeakBurst: importUint64(row, "pbs")}
		if err := importRequire(row, key, "type", "meter_type"); err != nil {
			i.refuse("Scheduler", name, err, key)
			continue
		}
		i.object("Scheduler", name, s, key)
	}
}

func (i *importer) qosBindings() {
	queues := map[string][]string{}
	for _, name := range i.rows("QUEUE") {
		if port, queue, ok := strings.Cut(name, "|"); ok && i.db["QUEUE|"+name]["scheduler"] != "" {
			if strings.ContainsAny(port+queue, ",-") {
				i.refuse("QoSBinding", port, errors.New("the row binds several ports or queues at once; a SwitchQoSBinding writes one row per port and queue"), "QUEUE|"+name)
				continue
			}
			queues[port] = append(queues[port], queue)
		}
	}
	ports := map[string]bool{}
	for port := range queues {
		ports[port] = true
	}
	for _, name := range i.rows("PORT_QOS_MAP") {
		ports[name] = true
	}
	for _, port := range slices.SortedFunc(maps.Keys(ports), importCompare) {
		mapKey := "PORT_QOS_MAP|" + port
		row := i.db[mapKey]
		s := &api.SwitchQoSBindingSpec{NetworkResourceSpec: importCommon, InterfaceName: port}
		if strings.Contains(port, ",") {
			i.refuse("QoSBinding", port, errors.New("the row binds several ports at once; a SwitchQoSBinding writes one row per port"), mapKey)
			continue
		}
		type binding struct {
			key, field string
			set        func(on bool)
		}
		var all []binding
		for typ, field := range map[string]*api.QoSPolicyName{"DSCPToTC": &s.DSCPToTC, "Dot1pToTC": &s.Dot1pToTC, "TCToQueue": &s.TCToQueue, "TCToPriorityGroup": &s.TCToPriorityGroup} {
			name := row[qosMapKinds[typ].field]
			if name == "" {
				continue
			}
			all = append(all, binding{mapKey, qosMapKinds[typ].field, func(on bool) {
				*field = ""
				if on {
					*field = api.QoSPolicyName(name)
				}
			}})
		}
		slices.SortFunc(all, func(a, b binding) int { return strings.Compare(a.field, b.field) })
		for _, queue := range queues[port] {
			key := "QUEUE|" + port + "|" + queue
			index := importUint32(queue)
			if index == nil {
				i.refuse("QoSBinding", port, errors.New("the queue is no number"), key)
				continue
			}
			b := api.QoSQueueBinding{Index: *index, Scheduler: api.QoSPolicyName(i.db[key]["scheduler"])}
			all = append(all, binding{key, "scheduler", func(on bool) {
				s.Queues = slices.DeleteFunc(s.Queues, func(q api.QoSQueueBinding) bool { return q == b })
				if on {
					s.Queues = append(s.Queues, b)
				}
			}})
		}
		// Every reference is adopted by itself.
		var good []binding
		for _, b := range all {
			b.set(true)
			_, err := i.plan("QoSBinding", port, s)
			b.set(false)
			if err != nil {
				importSet(i.why, b.key, b.field, fmt.Sprintf("not in the SwitchQoSBinding for %s: %v", port, err))
				continue
			}
			good = append(good, b)
		}
		keys := []string{mapKey}
		for _, b := range good {
			if b.field == "scheduler" {
				if len(s.Queues) == importMaxPortQueues {
					importSet(i.why, b.key, b.field, fmt.Sprintf("a SwitchConfig binds at most %d queues per port", importMaxPortQueues))
					continue
				}
				keys = append(keys, b.key)
			}
			b.set(true)
		}
		if len(good) > 0 {
			i.object("QoSBinding", port, s, keys...)
		}
	}
}

func (i *importer) bufferPools() {
	for _, name := range i.rows("BUFFER_POOL") {
		key := "BUFFER_POOL|" + name
		row := i.db[key]
		if err := importRequire(row, key, "type", "mode", "size"); err != nil {
			i.refuse("BufferPool", name, err, key)
			continue
		}
		s := &api.SwitchBufferPoolSpec{NetworkResourceSpec: importCommon, Name: api.BufferName(name), Type: row["type"], Mode: row["mode"], Size: importUint64(row, "size"), Xoff: importUint64(row, "xoff")}
		i.object("BufferPool", name, s, key)
	}
}

func (i *importer) bufferProfiles() {
	for _, name := range i.rows("BUFFER_PROFILE") {
		key := "BUFFER_PROFILE|" + name
		row := i.db[key]
		if err := importRequire(row, key, "pool", "size"); err != nil {
			i.refuse("BufferProfile", name, err, key)
			continue
		}
		s := &api.SwitchBufferProfileSpec{NetworkResourceSpec: importCommon, Name: api.BufferName(name), Pool: api.BufferName(row["pool"]), Size: importUint64(row, "size"),
			StaticThreshold: importUint64(row, "static_th"), Xon: importUint64(row, "xon"), Xoff: importUint64(row, "xoff"), XonOffset: importUint64(row, "xon_offset")}
		if n, err := strconv.ParseInt(row["dynamic_th"], 10, 32); err == nil {
			v := int32(n)
			s.DynamicThreshold = &v
		}
		i.object("BufferProfile", name, s, key)
	}
}

func (i *importer) bufferPGs() {
	i.bufferBindings("BufferPG", "BUFFER_PG", importMaxPortPGs, func(port, selector, profile string) any {
		return &api.SwitchBufferPGSpec{NetworkResourceSpec: importCommon, InterfaceName: port, Range: selector, Profile: api.BufferName(profile)}
	})
}

func (i *importer) bufferQueues() {
	i.bufferBindings("BufferQueue", "BUFFER_QUEUE", importMaxPortQueues, func(port, selector, profile string) any {
		return &api.SwitchBufferQueueSpec{NetworkResourceSpec: importCommon, InterfaceName: port, Range: selector, Profile: api.BufferName(profile)}
	})
}

func (i *importer) bufferBindings(kind, table string, most int, spec func(port, selector, profile string) any) {
	perPort := map[string]int{}
	for _, name := range i.rows(table) {
		key := table + "|" + name
		port, selector, _ := strings.Cut(name, "|")
		var err error
		switch {
		case strings.Contains(port, ","):
			err = fmt.Errorf("the row binds several ports at once; a Switch%s writes one row per port", kind)
		case perPort[port] >= most:
			err = fmt.Errorf("a SwitchConfig holds at most %d of them per port", most)
		}
		if err != nil {
			i.refuse(kind, name, err, key)
			continue
		}
		if i.object(kind, port+"/"+selector, spec(port, selector, i.db[key]["profile"]), key) {
			perPort[port]++
		}
	}
}
