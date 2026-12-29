// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"maps"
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
	importAdminField = "a SwitchInterface manages the admin state only with the annotation sonic.k8c.io/manage-admin-state, which acts even with managementPolicy Observe; set adminState and the annotation yourself if the operator should manage it"
	importHidden     = "the reason names a value that can be a secret and is withheld"
)

// gaps reports every row and field of the snapshot that no reported object
// covers, without values. Rows of one table with the same fields and the same
// reason are one gap.
func (i *importer) gaps() {
	secrets := importSecrets(i.db)
	type group struct{ table, fields, reason string }
	found := map[group]*switchcommand.ImportGap{}
	for _, key := range slices.SortedFunc(maps.Keys(i.db), importCompare) {
		table, row, _ := strings.Cut(key, "|")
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
			if importNames(reason, secrets) {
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
	if table == "DEVICE_METADATA" {
		return importNoTable // a SwitchBGP writes it only in a mode that no SwitchConfig carries
	}
	known := slices.Contains([]string{"NTP", "NTP_SERVER", "SNMP", "SNMP_COMMUNITY", "SNMP_USER", "MGMT_INTERFACE"}, table)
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
