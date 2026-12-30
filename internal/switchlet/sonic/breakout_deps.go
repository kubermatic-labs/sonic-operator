// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// Dependency rules of a breakout transition.
//
// Upstream (sonic-utilities 202511, config/config_mgmt.py
// ConfigMgmtDPB._deletePorts) refuses a breakout without -f when any YANG
// leafref points at a port it deletes (sonic_yang.find_data_dependencies on
// /sonic-port:sonic-port/PORT/PORT_LIST[name=...]/name). The leafrefs to
// PORT name in sonic-yang-models 202511 are, among others: VLAN_MEMBER,
// PORTCHANNEL_MEMBER, INTERFACE, VLAN_SUB_INTERFACE (parent), ACL_TABLE
// ports, BUFFER_PG, BUFFER_QUEUE, BUFFER_PORT_INGRESS_PROFILE_LIST,
// BUFFER_PORT_EGRESS_PROFILE_LIST, PORT_QOS_MAP, QUEUE, CABLE_LENGTH, PFC_WD,
// MIRROR_SESSION (src_port/dst_port), DHCP_RELAY/DHCP_SERVER interfaces,
// LLDP_PORT, MUX_CABLE, PORT_STORM_CONTROL, PORT_PFC_ASYM,
// SFLOW_SESSION, NEIGH and STP_PORT. With -f the CLI deletes them all.
//
// The switchlet never imitates -f. It scans every CONFIG_DB entry for the names
// (and aliases) of the ports the transition deletes or creates, in keys,
// field names and field values, which covers the leafref list above and
// tables without a YANG model. A table that does not refer to these ports is
// not a dependency (kubermatic-labs/sonic-operator#157: BGP_NEIGHBOR,
// LOOPBACK_INTERFACE and other unrelated tables no longer block). Each
// referring entry is one of:
//
//   - a per-port default that SONiC renders for every port (the buffer and
//     QoS templates of sonic-config-engine, buffers_config.j2 and
//     qos_config.j2, and the PFC watchdog defaults): it belongs to the port,
//     and the breakout removes it with the port and creates the same rows for
//     the new ports, as `config interface breakout -f -l` does with
//     port_breakout_config_db.json. A row counts as default only when it is
//     identical, with the port name substituted, to the rows most other
//     ports of the switch carry; see breakoutDefaultTemplate;
//   - owned by the operator (a network journal record):
//     refused, naming the owner; the operator must move its claim first,
//     because deleting it here would silently drop the operator's intent;
//   - anything else (foreign): refused. It is never deleted.

// breakoutDefaultTables are the per-port tables whose rows SONiC renders for
// every port: "TABLE|<port>" and "TABLE|<port>|<suffix>". CABLE_LENGTH holds
// one field per port and is handled separately.
var breakoutDefaultTables = map[string]bool{
	"BUFFER_PG":                        true,
	"BUFFER_QUEUE":                     true,
	"BUFFER_PORT_INGRESS_PROFILE_LIST": true,
	"BUFFER_PORT_EGRESS_PROFILE_LIST":  true,
	"PORT_QOS_MAP":                     true,
	"QUEUE":                            true,
	"PFC_WD":                           true,
}

// breakoutLossless matches the lossless priority-group profiles the
// traditional buffer manager (buffermgrd) writes itself for a port's speed
// and cable length; they are removed with the port but never copied to a
// new port, where buffermgrd writes the one for its speed.
var breakoutLossless = regexp.MustCompile(`^(\[BUFFER_PROFILE(_TABLE)?\|)?pg_lossless_[0-9]+_[0-9]+m_profile\]?$`)

// breakoutDefaults are the per-port default rows a transition removes and
// creates. Keys are CONFIG_DB keys; for CABLE_LENGTH rows only the fields of
// the affected ports are listed.
type breakoutDefaults struct {
	Remove vlanChangeDB `json:"remove,omitempty"`
	Create vlanChangeDB `json:"create,omitempty"`
	// Lossless are the priority groups whose rows buffermgrd writes itself.
	Lossless breakoutLosslessGroups `json:"lossless,omitempty"`
}

// breakoutLosslessGroups are priority groups as the keys of BUFFER_PG have
// them ("3-4").
type breakoutLosslessGroups []string

// row reports a row buffermgrd writes itself: a BUFFER_PG row of one of the
// groups whose only field is profile, naming a lossless priority-group profile.
// A row of another group, with any other field or in another table is not
// buffermgrd's, even if one of its values looks like a lossless profile.
func (g breakoutLosslessGroups) row(key string, fields map[string]string) bool {
	parts := strings.Split(key, "|")
	return len(parts) == 3 && parts[0] == "BUFFER_PG" && slices.Contains(g, parts[2]) &&
		len(fields) == 1 && breakoutLossless.MatchString(fields["profile"])
}

// breakoutPFCGroups returns the priority groups buffermgrd writes for
// pfc_enable, one for every run of consecutive priorities
// (generateIdListFromMap in sonic-swss): "3,4,6" gives "3-4" and "6".
func breakoutPFCGroups(pfcEnable string) []string {
	enabled := map[int]bool{}
	for value := range strings.SplitSeq(pfcEnable, ",") {
		if id, err := strconv.ParseUint(value, 10, 8); err == nil {
			enabled[int(id)] = true
		}
	}
	var out []string
	for _, first := range slices.Sorted(maps.Keys(enabled)) {
		if enabled[first-1] {
			continue
		}
		last := first
		for enabled[last+1] {
			last++
		}
		if last == first {
			out = append(out, strconv.Itoa(first))
		} else {
			out = append(out, fmt.Sprintf("%d-%d", first, last))
		}
	}
	return out
}

// breakoutLosslessOf returns the priority groups buffermgrd writes for ports:
// those of pfc_enable in their PORT_QOS_MAP rows, and those for which more
// than half of the unaffected ports have a lossless profile.
func breakoutLosslessOf(db vlanChangeDB, ports, unaffected []string) breakoutLosslessGroups {
	groups := map[string]bool{}
	for _, port := range ports {
		for _, group := range breakoutPFCGroups(db["PORT_QOS_MAP|"+port]["pfc_enable"]) {
			groups[group] = true
		}
	}
	counts := map[string]int{}
	for _, port := range unaffected {
		for suffix, fields := range breakoutPortRows(db, "BUFFER_PG", port) {
			if breakoutLossless.MatchString(fields["profile"]) {
				counts[strings.TrimPrefix(suffix, "|")]++
			}
		}
	}
	for group, n := range counts {
		if 2*n > len(unaffected) {
			groups[group] = true
		}
	}
	return slices.Sorted(maps.Keys(groups))
}

// breakoutPortRows returns the rows of table that belong to port, keyed by
// the key suffix after the port ("" for "TABLE|port").
func breakoutPortRows(db vlanChangeDB, table, port string) map[string]map[string]string {
	out := map[string]map[string]string{}
	prefix := table + "|" + port
	for key, fields := range db {
		switch {
		case key == prefix:
			out[""] = fields
		case strings.HasPrefix(key, prefix+"|"):
			out[strings.TrimPrefix(key, prefix)] = fields
		}
	}
	return out
}

// breakoutRowSignature is a comparable form of a port's rows in one table:
// the port name is replaced, lossless profiles are reduced to a marker. The
// rows buffermgrd writes itself are left out: on Mellanox and Barefoot it
// deletes them while a port is admin down (doSpeedUpdateTask in buffermgr.cpp
// of sonic-swss 202511), so two ports with the same defaults can differ in
// them.
func breakoutRowSignature(table string, rows map[string]map[string]string, port string, lossless breakoutLosslessGroups) string {
	norm := map[string]map[string]string{}
	for suffix, fields := range rows {
		if lossless.row(table+"|"+port+suffix, fields) {
			continue
		}
		f := map[string]string{}
		for k, v := range fields {
			if breakoutLossless.MatchString(v) {
				v = "<lossless>"
			}
			f[k] = strings.ReplaceAll(v, port, "<port>")
		}
		norm[suffix] = f
	}
	data, _ := json.Marshal(norm)
	return string(data)
}

// breakoutDefaultTemplate returns the signature that more than half of the
// unaffected ports carry in table, and the rows of one such port.
func breakoutDefaultTemplate(db vlanChangeDB, table string, unaffected []string, lossless breakoutLosslessGroups) (string, map[string]map[string]string, string) {
	counts := map[string]int{}
	example := map[string]string{}
	for _, port := range unaffected {
		sig := breakoutRowSignature(table, breakoutPortRows(db, table, port), port, lossless)
		counts[sig]++
		if example[sig] == "" {
			example[sig] = port
		}
	}
	for sig, n := range counts {
		if 2*n > len(unaffected) {
			return sig, breakoutPortRows(db, table, example[sig]), example[sig]
		}
	}
	return "", nil, ""
}

// breakoutCableTemplate returns, for one CABLE_LENGTH row, the value more
// than half of the unaffected ports carry.
func breakoutCableTemplate(fields map[string]string, unaffected []string) string {
	counts := map[string]int{}
	for _, port := range unaffected {
		counts[fields[port]]++
	}
	for value, n := range counts {
		if value != "" && 2*n > len(unaffected) {
			return value
		}
	}
	return ""
}

func breakoutDependencyPattern(names []string, aliases []string) *regexp.Regexp {
	refs := []string{}
	for _, name := range names {
		refs = append(refs, regexp.QuoteMeta(name))
		// SONiC also names sub-interfaces by the short form of the parent
		// (VLAN_SUB_INTERFACE|Eth0.10 for Ethernet0.10).
		if short := breakoutShortName(name); short != "" {
			refs = append(refs, regexp.QuoteMeta(short))
		}
	}
	for _, alias := range aliases {
		if alias != "" {
			refs = append(refs, regexp.QuoteMeta(alias))
		}
	}
	sort.Strings(refs)
	return regexp.MustCompile(`(^|[^a-zA-Z0-9])(` + strings.Join(refs, "|") + `)([^a-zA-Z0-9]|$)`)
}

// breakoutShortName returns the short sub-interface form of an Ethernet
// port name ("Eth0" for "Ethernet0"), as sonic-utilities' subintf naming
// uses it, or "".
func breakoutShortName(name string) string {
	if _, ok := ethernetNumber(name); !ok {
		return ""
	}
	return "Eth" + strings.TrimPrefix(name, "Ethernet")
}

// breakoutOpaqueSelector reports a selector that may include any port.
func breakoutOpaqueSelector(value string) bool {
	return strings.EqualFold(strings.TrimSpace(value), "all")
}

// breakoutDependencies classifies the CONFIG_DB entries that refer to the
// ports a transition deletes (the children of the current mode) or creates
// (those of the target mode). It returns the per-port defaults to remove and
// create, or an error naming every blocking entry. owners maps CONFIG_DB keys
// to the operator record that owns them.
//
//nolint:gocyclo // One classification per entry kind; split only with dedicated tests.
func breakoutDependencies(db vlanChangeDB, p *breakoutPlatform, currentMode, targetMode string, owners map[string]string) (*breakoutDefaults, error) {
	deleted := slices.Sorted(maps.Keys(p.Modes[currentMode]))
	created := slices.Sorted(maps.Keys(p.Modes[targetMode]))
	affected := map[string]bool{}
	for _, name := range append(slices.Clone(deleted), created...) {
		affected[name] = true
	}
	// Every name any mode can produce is reserved for this parent: an entry
	// naming one of them refers to a port the parent may create.
	for name := range breakoutNames(p) {
		affected[name] = true
	}
	names := slices.Sorted(maps.Keys(affected))
	aliases := []string{}
	for _, name := range names {
		if alias := db["PORT|"+name]["alias"]; alias != "" {
			aliases = append(aliases, alias)
		}
	}
	for _, fields := range p.Modes[targetMode] {
		aliases = append(aliases, fields["alias"])
	}
	ref := breakoutDependencyPattern(names, aliases)
	isDeleted := map[string]bool{}
	for _, name := range deleted {
		isDeleted[name] = true
	}
	var unaffected []string
	for key := range db {
		if name, ok := strings.CutPrefix(key, "PORT|"); ok && !affected[name] {
			unaffected = append(unaffected, name)
		}
	}
	sort.Strings(unaffected)

	defaults := &breakoutDefaults{Remove: vlanChangeDB{}, Create: vlanChangeDB{}, Lossless: breakoutLosslessOf(db, deleted, unaffected)}
	var blocking []string
	block := func(entry, why string) { blocking = append(blocking, entry+" ("+why+")") }
	templates := map[string]struct {
		sig     string
		rows    map[string]map[string]string
		example string
	}{}
	template := func(table string) (string, map[string]map[string]string, string) {
		t, ok := templates[table]
		if !ok {
			t.sig, t.rows, t.example = breakoutDefaultTemplate(db, table, unaffected, defaults.Lossless)
			templates[table] = t
		}
		return t.sig, t.rows, t.example
	}
	// defaultTables records, per default table, whether every deleted port
	// carried the default rows; only then are they created for new ports.
	defaultTables := map[string]int{}

	for _, key := range slices.Sorted(maps.Keys(db)) {
		fields := db[key]
		table, identity, _ := strings.Cut(key, "|")
		switch {
		case table == "PORT" && affected[identity]:
			continue // The layout itself; checked by breakoutConfigMatches.
		case table == "BREAKOUT_CFG":
			continue // Other parents' modes name their own parents only.
		}
		for _, segment := range strings.Split(identity, "|") {
			if breakoutOpaqueSelector(segment) {
				block(key, "opaque selector may include the port")
			}
		}
		for field, value := range fields {
			if breakoutOpaqueSelector(value) && (strings.Contains(strings.ToLower(field), "port") || strings.Contains(strings.ToLower(field), "member")) {
				block(key, "opaque selector may include the port")
			}
		}
		if table == "CABLE_LENGTH" {
			value := breakoutCableTemplate(fields, unaffected)
			for field, v := range fields {
				if !ref.MatchString(field) && !ref.MatchString(v) {
					continue
				}
				switch {
				case owners[key] != "":
					block(key, "owned by "+owners[key])
				case isDeleted[field] && value != "" && v == value:
					if defaults.Remove[key] == nil {
						defaults.Remove[key] = map[string]string{}
					}
					defaults.Remove[key][field] = v
				default:
					block(key+" field "+field, "foreign")
				}
			}
			if n := len(defaults.Remove[key]); n > 0 && n < len(deleted) {
				// Removing what some deleted ports carry and creating nothing
				// would drop the default; refuse instead of guessing.
				block(key, partialDefault(deleted, func(port string) bool { _, ok := defaults.Remove[key][port]; return ok }))
			}
			if len(defaults.Remove[key]) == len(deleted) && value != "" {
				for _, name := range created {
					if defaults.Create[key] == nil {
						defaults.Create[key] = map[string]string{}
					}
					defaults.Create[key][name] = value
				}
			}
			continue
		}
		referred := ref.MatchString(key)
		for field, value := range fields {
			referred = referred || ref.MatchString(field) || ref.MatchString(value)
		}
		if !referred {
			continue
		}
		if owners[key] != "" {
			block(key, "owned by "+owners[key])
			continue
		}
		if breakoutDefaultTables[table] {
			port, _, _ := strings.Cut(identity, "|")
			sig, _, _ := template(table)
			rows := breakoutPortRows(db, table, port)
			if isDeleted[port] && (defaults.Lossless.row(key, fields) || sig != "" && breakoutRowSignature(table, rows, port, defaults.Lossless) == sig) {
				defaults.Remove[key] = maps.Clone(fields)
				continue
			}
			block(key, "foreign: not the per-port default of this switch")
			continue
		}
		block(key, "foreign")
	}
	// Create the default rows of every table that all deleted ports carried.
	own := breakoutWithoutLossless(defaults.Remove, defaults.Lossless)
	hasDefault := func(table, port string) bool { return len(breakoutPortRows(own, table, port)) > 0 }
	for _, port := range deleted {
		for table := range breakoutDefaultTables {
			if hasDefault(table, port) {
				defaultTables[table]++
			}
		}
	}
	for _, table := range slices.Sorted(maps.Keys(defaultTables)) {
		n := defaultTables[table]
		if n > 0 && n < len(deleted) {
			// Removing the rows some deleted ports carry and creating none
			// would drop the default; refuse instead of guessing.
			reason := partialDefault(deleted, func(port string) bool { return hasDefault(table, port) })
			for _, key := range slices.Sorted(maps.Keys(defaults.Remove)) {
				if strings.HasPrefix(key, table+"|") {
					block(key, reason)
				}
			}
			continue
		}
		if n != len(deleted) {
			continue
		}
		_, rows, example := template(table)
		for _, name := range created {
			for suffix, fields := range rows {
				out := map[string]string{}
				lossless := false
				for k, v := range fields {
					if breakoutLossless.MatchString(v) {
						lossless = true
					}
					out[k] = strings.ReplaceAll(v, example, name)
				}
				if !lossless {
					defaults.Create[table+"|"+name+suffix] = out
				}
			}
		}
	}
	if len(blocking) > 0 {
		sort.Strings(blocking)
		blocking = slices.Compact(blocking)
		shown := blocking
		if len(shown) > 20 {
			shown = shown[:20]
		}
		more := ""
		if len(blocking) > len(shown) {
			more = fmt.Sprintf(" and %d more", len(blocking)-len(shown))
		}
		return nil, fmt.Errorf("breakout of %s refused: CONFIG_DB entries refer to ports it deletes or creates: %s%s. Remove or move them first; the switchlet deletes no configuration it does not own", p.Port, strings.Join(shown, ", "), more)
	}
	return defaults, nil
}

// breakoutOwners maps the CONFIG_DB keys that records of the network journal
// cover to the claim that owns them.
func breakoutOwners(network *networkJournalState) map[string]string {
	owners := map[string]string{}
	if network == nil {
		return owners
	}
	for _, id := range slices.Sorted(maps.Keys(network.Records)) {
		r := network.Records[id]
		rows := []vlanChangeDB{r.Fields, r.Owned}
		if r.Pending != nil {
			rows = append(rows, r.Pending.After)
		}
		for _, db := range rows {
			for key := range db {
				owners[key] = r.Kind + " " + id
			}
		}
	}
	return owners
}

// partialDefault explains a per-port default that only some of the deleted
// ports carry.
func partialDefault(deleted []string, has func(string) bool) string {
	var without []string
	for _, port := range deleted {
		if !has(port) {
			without = append(without, port)
		}
	}
	return "per-port default missing on " + strings.Join(without, ",") + "; give all deleted ports the default or none"
}
