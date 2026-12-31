// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"maps"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/kubermatic-labs/sonic-operator/internal/switchcommand"
)

const (
	importNoTable    = "the operator has no kind for this table"
	importNoField    = "the kind for this table has no field for it"
	importNoObject   = "it belongs to no object that could be imported; the row it refers to may be missing"
	importNotSet     = "the object for this row does not set it, and leaves it as it is"
	importAdminField = "a SwitchInterface manages the admin state only with managementPolicy Manage and the annotation sonic.k8c.io/manage-admin-state; set adminState and both yourself if the operator should manage it"
	importImageZone  = "it is the time zone that every SONiC image sets; set timeZone of a SwitchSystem yourself if the operator should manage it"
	importHidden     = "the reason names a value and is withheld"
	importUnknown    = "the switchlet does not know this table, so its keys and field names could be secrets; on the switch, sonic-db-cli CONFIG_DB KEYS 'TABLE|*' lists the rows"
)

// importStandardTables are SONiC's tables without a kind whose keys and field
// names are part of SONiC's schema, or name interfaces, addresses and features.
// The rows of any other table that the operator does not know are counted,
// not named: what somebody added there can be a secret.
var importStandardTables = func() map[string]bool {
	out := map[string]bool{}
	for _, table := range strings.Fields(`
		AAA ASIC_SENSORS AUTO_TECHSUPPORT AUTO_TECHSUPPORT_FEATURE BANNER_MESSAGE BGP_ALLOWED_PREFIXES
		BGP_BBR BGP_DEVICE_GLOBAL BGP_INTERNAL_NEIGHBOR BGP_MONITORS BGP_PEER_RANGE BGP_SENTINELS BMP
		BREAKOUT_CFG BUFFER_PORT_EGRESS_PROFILE_LIST BUFFER_PORT_INGRESS_PROFILE_LIST CABLE_LENGTH CHASSIS_MODULE
		CONFIG_DB_INITIALIZED CONSOLE_PORT CONSOLE_SWITCH COPP_GROUP COPP_TRAP CRM DEFAULT_LOSSLESS_BUFFER_PARAMETER
		DEVICE_METADATA DEVICE_NEIGHBOR DEVICE_NEIGHBOR_METADATA DHCP_SERVER_IPV4 DHCP_SERVER_IPV4_PORT DNS_NAMESERVER DNS_OPTIONS
		FEATURE FLEX_COUNTER_TABLE HEARTBEAT KDUMP KUBERNETES_MASTER LLDP LLDP_PORT LOGGER LOSSLESS_TRAFFIC_PATTERN
		MAP_PFC_PRIORITY_TO_QUEUE MCLAG_UNIQUE_IP MEMORY_STATISTICS MGMT_PORT MGMT_VRF_CONFIG MID_PLANE_BRIDGE MIRROR_SESSION
		MUX_CABLE NEIGH PBH_HASH PBH_HASH_FIELD PBH_RULE PBH_TABLE PEER_SWITCH PFC_PRIORITY_TO_PRIORITY_GROUP_MAP PFC_WD
		PORT_STORM_CONTROL PORTCHANNEL_INTERFACE POLICER SAG SAG_GLOBAL SFLOW SFLOW_COLLECTOR SFLOW_SESSION SSH_SERVER
		STP STP_PORT STP_VLAN STP_VLAN_PORT SUPPRESS_ASIC_SDK_HEALTH_EVENT SWITCH_HASH SWITCH_TRIMMING SYSLOG_CONFIG
		SYSLOG_CONFIG_FEATURE SYSLOG_SERVER SYSTEM_DEFAULTS TACPLUS TACPLUS_SERVER RADIUS RADIUS_SERVER TELEMETRY
		TUNNEL VERSIONS VLAN_SUB_INTERFACE VNET VNET_ROUTE VNET_ROUTE_TUNNEL VOQ_INBAND_INTERFACE WARM_RESTART WRED_PROFILE
		XCVRD_LOG ZTP`) {
		out[table] = true
	}
	return out
}()

// importKnownTable reports whether a table is the operator's or SONiC's.
func importKnownTable(table string) bool {
	return importStandardTables[table] || importDefaultReason(table, "") != importNoTable
}

// gaps reports every row and field of the snapshot that no reported object
// covers, without values. Rows of one table with the same fields and the same
// reason are one gap.
func (i *importer) gaps() {
	secrets := importSecrets(i.db)
	type group struct{ table, fields, reason string }
	found := map[group]*switchcommand.ImportGap{}
	known := map[string]bool{}
	for key := range i.db {
		table, _, _ := strings.Cut(key, "|")
		if _, ok := known[table]; !ok {
			known[table] = importKnownTable(table)
		}
	}
	for _, key := range slices.SortedFunc(maps.Keys(i.db), importCompare) {
		if i.ctx.Err() != nil {
			return // ImportSnapshot drops the report
		}
		table, row, _ := strings.Cut(key, "|")
		if !known[table] {
			// Such a table is in no object.
			g := group{table: table, reason: importUnknown}
			if found[g] == nil {
				found[g] = &switchcommand.ImportGap{Table: table, Reason: importUnknown}
			}
			found[g].Withheld++
			continue
		}
		byReason := map[string][]string{}
		for _, f := range slices.Sorted(maps.Keys(i.db[key])) {
			if _, ok := i.covered[key][f]; ok {
				continue
			}
			reason := i.why[key][f]
			if reason == "" {
				reason = importDefaultReason(table, f)
				if reason == importNoObject && len(i.covered[key]) > 0 {
					reason = importNotSet
				}
			}
			// CONFIG_DB marks a list with an @, config_db.json does not.
			f = strings.TrimSuffix(f, "@")
			if table == "SNMP" && row == "CONTACT" {
				f = importWithheld // the first word of the contact
			}
			byReason[reason] = append(byReason[reason], f)
		}
		// NULL is SONiC's placeholder of a row without fields: it is not
		// configuration of its own, but the row is, unless an object holds a
		// field of it.
		for reason, fields := range byReason {
			rest := slices.DeleteFunc(slices.Clone(fields), func(f string) bool { return f == "NULL" })
			if len(rest) == 0 && (len(i.covered[key]) > 0 || len(byReason) > 1) {
				delete(byReason, reason)
				continue
			}
			byReason[reason] = rest
		}
		for _, reason := range slices.Sorted(maps.Keys(byReason)) {
			fields := byReason[reason]
			if reason = importWithoutQuotes(reason); importNames(reason, secrets) || importNames(reason, importRowValues(i.db[key], i.keyParts())) {
				reason = importHidden
			}
			g := group{table, strings.Join(fields, "\x00"), reason}
			if found[g] == nil {
				found[g] = &switchcommand.ImportGap{Table: table, Fields: fields, Reason: reason}
			}
			if importSecretTable(table) {
				found[g].Withheld++
			} else {
				found[g].Keys = append(found[g].Keys, row)
			}
		}
	}
	for _, g := range slices.SortedFunc(maps.Keys(found), func(a, b group) int {
		return strings.Compare(a.table+"\x00"+a.fields+"\x00"+a.reason, b.table+"\x00"+b.fields+"\x00"+b.reason)
	}) {
		i.report.Gaps = append(i.report.Gaps, *found[g])
	}
}

func importDefaultReason(table, field string) string {
	if table == "PORT" && field == portAdminStatus {
		return importAdminField
	}
	if table == "BGP_NEIGHBOR" && (field == bgpKeepaliveField || field == bgpHoldtimeField) {
		return importNoField // a switchlet writes them only for BFD
	}
	if table == "DEVICE_METADATA" {
		return importNoTable // a SwitchBGP writes it only in a mode that no SwitchConfig carries
	}
	known := slices.Contains([]string{"NTP", "NTP_SERVER", "SNMP", "SNMP_COMMUNITY", "SNMP_USER", "MGMT_INTERFACE", "SYSLOG_SERVER", "DNS_NAMESERVER"}, table)
	for _, kind := range ImportedKinds() {
		allowed, writes := networkKindFields[kind][table]
		if !writes {
			continue
		}
		known = true
		if allowed == "" || slices.Contains(strings.Fields(allowed), field) {
			return importNoObject
		}
	}
	if known {
		return importNoField
	}
	return importNoTable
}

// importSecretTable reports whether the keys of a table are, or may be,
// secrets: SNMP communities and users, and every other table whose name says
// so. The BGP community sets are not.
func importSecretTable(table string) bool {
	if strings.HasSuffix(table, "COMMUNITY_SET") {
		return false
	}
	return importSecretName(table) || slices.ContainsFunc(importWords(table), func(w string) bool { return w == "user" || w == "users" })
}

func importSecretName(name string) bool {
	return slices.ContainsFunc(importWords(name), func(w string) bool {
		return w == "community" || strings.HasSuffix(w, "key") || w == "keys" || w == "psk" || w == "cak" || strings.HasPrefix(w, "pass") || strings.HasPrefix(w, "secret") ||
			strings.HasPrefix(w, "token") || strings.HasPrefix(w, "credential")
	})
}

func importWords(name string) []string {
	return strings.FieldsFunc(strings.ToLower(name), func(r rune) bool { return !unicode.IsLetter(r) })
}

// importSecrets returns what a reason must not name: the keys of the tables
// with secret keys, and the values of fields that are named like a secret.
func importSecrets(db vlanChangeDB) []string {
	var out []string
	for key, row := range db {
		table, name, _ := strings.Cut(key, "|")
		if importSecretTable(table) {
			out = append(out, name)
		}
		for f, v := range row {
			// Values such as yes or 1 say nothing and occur in every reason.
			if len(v) > 3 && importSecretName(f) && v != "true" && v != "false" && v != "none" && v != "auto" {
				out = append(out, v)
			}
		}
	}
	return out
}

// importNames reports whether text has one of the secrets as a word, or a
// longer one anywhere.
func importNames(text string, secrets []string) bool {
	word := func(b byte) bool {
		return b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= 0x80
	}
	for _, s := range secrets {
		if s == "" {
			continue
		}
		for at := 0; at < len(text); at++ {
			n := strings.Index(text[at:], s)
			if n < 0 {
				break
			}
			at += n
			end := at + len(s)
			if len(s) > 5 || ((at == 0 || !word(text[at-1])) && (end == len(text) || !word(text[end]))) {
				return true
			}
		}
	}
	return false
}

var importQuoted = regexp.MustCompile(`"(?:[^"\\]|\\.)*"`)

// importWithoutQuotes returns a reason without its quoted parts: the errors of
// strconv, of net/netip and of the planners quote the value they refuse.
func importWithoutQuotes(reason string) string {
	return importQuoted.ReplaceAllString(reason, `"`+importWithheld+`"`)
}

// keyParts returns the parts of every key that is shown, such as Vlan10. A value
// that is one of them is a reference, and the report names it anyway.
func (i *importer) keyParts() map[string]bool {
	if i.named != nil {
		return i.named
	}
	i.named = map[string]bool{}
	shown := map[string]bool{}
	for key := range i.db {
		table, _, _ := strings.Cut(key, "|")
		if _, ok := shown[table]; !ok {
			shown[table] = importKnownTable(table) && !importSecretTable(table)
		}
		if shown[table] {
			for _, part := range strings.Split(key, "|") {
				i.named[part] = true
			}
		}
	}
	return i.named
}

// importRowValues returns the values of a row that a reason must not name:
// those that are no number, no common word and no part of a key.
func importRowValues(row map[string]string, names map[string]bool) []string {
	var out []string
	for _, v := range row {
		if len(v) > 3 && !names[v] && importUint32(v) == nil && !slices.Contains([]string{"true", "false", "none", "auto", "enabled", "disabled", "tagged", "untagged", "ingress", "egress", "active", "down", "both", "bytes", "packets", "NULL"}, v) {
			out = append(out, v)
		}
	}
	return out
}
