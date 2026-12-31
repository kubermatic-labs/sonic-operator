// SPDX-License-Identifier: Apache-2.0
package host

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// ErrForeign refuses the first claim of host settings that would change or
// remove settings the operator neither created nor adopted. Its text is the
// reason a network entry is refused with in the same case
// (types.EntryReasonForeignConflict).
var ErrForeign = errors.New("ForeignConflict")

type firstClaimKey struct{}

// withFirstClaim marks the tables that the write started with ctx claims for
// the first time. In them the native planner adds rows and fields, and
// refuses (refuseForeign) to change or remove any.
func withFirstClaim(ctx context.Context, tables []string) context.Context {
	return context.WithValue(ctx, firstClaimKey{}, tables)
}

// refuseForeign returns an ErrForeign when the change from db to after would
// change or remove a row of the tables that ctx claims for the first time.
// Callers pass the db their compare-and-swap compares against, so a row that
// appears after the check fails the write.
func refuseForeign(ctx context.Context, kind string, db, after Database) error {
	tables, _ := ctx.Value(firstClaimKey{}).([]string)
	return foreignError(kind, foreignRows(db, after, tables), true)
}

// refuseUndeclarable returns an ErrForeign when a table that ctx claims for the
// first time has a row no object can declare. Callers ask before they plan the
// change: the plan fails on such a row without naming it.
func refuseUndeclarable(ctx context.Context, kind string, db Database) error {
	tables, _ := ctx.Value(firstClaimKey{}).([]string)
	return foreignError(kind, describeRows(db, tables, func(table, row string) (bool, string) {
		return !rowDeclarable(table, row, db[table][row]), "has settings that an object cannot declare"
	}), false)
}

// rowDeclarable reports whether an object can declare the row: a row with
// other settings belongs to another writer, also once the table is claimed.
func rowDeclarable(table, row string, fields map[string]string) bool {
	switch table {
	case "MGMT_INTERFACE":
		for f, v := range fields {
			if f != "gwaddr" && (f != "NULL" || v != "NULL") {
				return false
			}
		}
	case "NTP":
		return row != "global" || fields["authentication"] != "enabled"
	case "NTP_SERVER":
		for f, v := range fields {
			if f != "NULL" || v != "NULL" {
				return false
			}
		}
	case syslogTable:
		return syslogRowDeclarable(row, fields)
	case dnsTable:
		for f, v := range fields {
			if f != "NULL" || v != "NULL" {
				return false
			}
		}
		return hostAddress(row)
	case "SNMP_COMMUNITY":
		return len(fields) == 1 && fields["TYPE"] == "RO"
	case "SNMP_USER":
		return snmpUserRowAdoptable(fields)
	}
	return true
}

// foreignError refuses to change or remove rows. declarable says whether an
// object can declare them as they are.
func foreignError(kind string, rows []string, declarable bool) error {
	if len(rows) == 0 {
		return nil
	}
	hint := ""
	if slices.ContainsFunc(rows, func(r string) bool { return strings.HasPrefix(r, "SNMP") }) {
		hint = " (and their values from " + snmpBootstrapPath + ", which SONiC imports when SNMP starts)"
	}
	const limit = 10
	if more := len(rows) - limit; more > 0 {
		rows = append(rows[:limit:limit], fmt.Sprintf("and %d more", more))
	}
	steps := "To take them over, declare them in the object as they are on the switch, and change them after that generation is applied. " +
		"To give them up, remove them from CONFIG_DB on the switch by hand" + hint + ", then change the object so that there is a new generation"
	// Never advise to remove an address or a field: the switch may be reached on
	// the address, forced_mgmt_routes may be its way to the cluster, and Redis
	// deletes a row with its last field.
	if kind == "Management" {
		steps = "Declare the addresses and gateways in the object as they are on the switch, and change them in the object after that generation is applied. " +
			"Do not remove an address on the switch by hand: you may reach the switch on it"
		if !declarable {
			steps = "Set the object to Observe, so that there is a new generation, and leave the management interface as it is. " +
				"Do not remove these rows or their fields by hand: that can cut the switch off. " +
				"See \"Settings of eth0 that an object cannot declare\" in docs/usage/host-resources.md"
		}
	}
	return fmt.Errorf("%w: the switch has %s settings that are not the operator's and that the object would change or remove; none of them was changed: %s. %s",
		ErrForeign, strings.ToLower(kind), strings.Join(rows, ", "), steps)
}

// foreignRows describes the writable rows of tables in db that after does not
// hold, or holds with another or without a field.
func foreignRows(db, after Database, tables []string) []string {
	return describeRows(db, tables, func(table, row string) (bool, string) {
		want, kept := after[table][row]
		var fields []string
		for _, f := range slices.Sorted(maps.Keys(db[table][row])) {
			if table == metadataTable && defaultTimeZone(db[table][row][f]) {
				continue // The image sets it, not somebody.
			}
			// NULL is the placeholder of a row without fields.
			if v, ok := want[f]; f != "NULL" && (!ok || v != db[table][row][f]) {
				fields = append(fields, f)
			}
		}
		detail := ""
		if kept && table != "SNMP" { // The field of SNMP|CONTACT is the contact.
			detail = strings.Join(fields, ", ")
		}
		return !kept || len(fields) > 0, detail
	})
}

// describeRows names the writable rows of tables that listed selects, each with
// its detail. It never returns a value, and only a number for the tables whose
// row names are credentials or user names.
func describeRows(db Database, tables []string, listed func(table, row string) (bool, string)) []string {
	var out []string
	for _, table := range tables {
		hidden := 0
		for _, row := range slices.Sorted(maps.Keys(db[table])) {
			if !hostRowWritable(table, row) {
				continue
			}
			ok, detail := listed(table, row)
			switch {
			case !ok:
			case table == "SNMP_COMMUNITY" || table == "SNMP_USER":
				hidden++
			case detail != "":
				out = append(out, fmt.Sprintf("%s (%s)", shownRow(table, row), detail))
			default:
				out = append(out, shownRow(table, row))
			}
		}
		if hidden > 0 {
			plural := "s"
			if hidden == 1 {
				plural = ""
			}
			out = append(out, fmt.Sprintf("%s (%d row%s, names not shown; list them on the switch with `sonic-db-cli CONFIG_DB KEYS '%s|*'`)", table, hidden, plural, table))
		}
	}
	return out
}

// shownRow names a row. Its name was not written by the operator: one that is
// not a plain address or name is not repeated.
func shownRow(table, row string) string {
	if !safeID.MatchString(strings.ReplaceAll(row, "|", "/")) {
		row = "(name not shown)"
	}
	return table + "|" + row
}

// systemClaimsFile records, in the native runtime state, which parts
// (ntpPart and the others) of the system settings the claims in host.json cover. It is not part
// of host.json: a rollback watchdog or switchlet of an earlier release refuses
// a host.json with a field it does not know.
const systemClaimsFile = "system.claims.json"

const (
	ntpPart  = "ntp"
	snmpPart = "snmp"
)

// partTables are the tables of each part.
var partTables = map[string][]string{ntpPart: ntpTables, snmpPart: snmpTables, syslogPart: {syslogTable}, dnsPart: {dnsTable}, timeZonePart: {metadataTable}}

type systemClaims struct {
	Claims []systemClaim `json:"claims"`
}

type systemClaim struct {
	Claim claim    `json:"claim"`
	Parts []string `json:"parts"`
	// Applied are the parts of a generation that is not confirmed yet and
	// whose claim is the same as before it (recordSystemClaim).
	Applied []string `json:"applied,omitempty"`
}

func systemParts(s System) []string {
	var out []string
	if s.NTP != nil {
		out = append(out, ntpPart)
	}
	if s.SNMP != nil {
		out = append(out, snmpPart)
	}
	if s.Syslog != nil {
		out = append(out, syslogPart)
	}
	if s.DNS != nil {
		out = append(out, dnsPart)
	}
	if s.TimeZone != "" {
		out = append(out, timeZonePart)
	}
	return out
}

// ownedSystemParts returns the parts that c, the claim in host.json, covers.
func (n *Native) ownedSystemParts(c *claim) ([]string, error) {
	if c == nil {
		return nil, nil
	}
	r, err := n.readSystemClaims()
	if err != nil {
		return nil, err
	}
	for _, entry := range r.Claims {
		if entry.Claim == *c {
			return entry.Parts, nil
		}
	}
	// The claim is from a switchlet that did not record its parts. It
	// restarted the daemon of each part it claimed, which left the owner's
	// activation receipt. A generation that was rolled back left one too. For
	// SNMP the bootstrap file tells them apart: a rollback puts back the
	// foreign one. For NTP nothing does, and a switch that is managed must
	// not be refused.
	var out []string
	for part, modes := range map[string][]string{ntpPart: {"chrony", "ntpsec"}, snmpPart: {"snmp"}} {
		for _, mode := range modes {
			present, err := n.runtimeMarked(mode + ".receipt.json")
			if err != nil {
				return nil, err
			}
			if !present {
				continue
			}
			receipt, err := n.readDaemonReceipt(mode)
			if err != nil {
				return nil, err
			}
			if receipt.Claim.Owner != c.Owner || receipt.Claim.Target != c.Target {
				continue
			}
			if part == ntpPart || n.wroteSNMPBootstrap() {
				out = append(out, part)
			}
		}
	}
	return out, nil
}

func (n *Native) readSystemClaims() (systemClaims, error) {
	var r systemClaims
	recorded, err := n.runtimeMarked(systemClaimsFile)
	if err != nil || !recorded {
		return r, err
	}
	b, err := os.ReadFile(filepath.Join(n.stateDir, systemClaimsFile))
	if err != nil || StrictDecode(b, &r) != nil {
		return r, ErrStorage
	}
	return r, nil
}

// wroteSNMPBootstrap reports whether the bootstrap file is one that
// snmpBootstrap wrote: JSON, which nobody else writes to a .yml file.
func (n *Native) wroteSNMPBootstrap() bool {
	b, err := n.read(snmpBootstrapPath)
	var v snmpStartup
	return err == nil && StrictDecode(b, &v) == nil
}

// unclaimedTables returns the tables q writes that c, the claim of its kind in
// host.json, does not cover.
func (n *Native) unclaimedTables(c *claim, q Request) ([]string, error) {
	if q.Kind == "Management" {
		if c != nil {
			return nil, nil
		}
		return managementTables, nil
	}
	owned, err := n.ownedSystemParts(c)
	if err != nil {
		return nil, fmt.Errorf("read which system settings are claimed (%s): %w", systemClaimsFile, err)
	}
	var out []string
	for _, part := range systemParts(*q.System) {
		if !slices.Contains(owned, part) {
			out = append(out, partTables[part]...)
		}
	}
	return out, nil
}

// recordSystemClaim records the parts of q before its claim replaces current
// in host.json. The entry of current stays, so that it is right again when a
// rollback, also by the watchdog, puts current back.
func (n *Native) recordSystemClaim(current *claim, q Request) error {
	next := systemClaim{Claim: *requestClaim(q), Parts: systemParts(*q.System)}
	r := systemClaims{}
	if current != nil {
		owned, err := n.ownedSystemParts(current)
		if err != nil {
			return err
		}
		if *current == next.Claim {
			// The revision is a generation number, which starts again for a
			// new SwitchConfig. One entry then stands for the claim before
			// and after a rollback: it covers what both do until the
			// generation is confirmed (settleSystemClaim).
			next.Applied = next.Parts
			next.Parts = slices.DeleteFunc(slices.Clone(next.Parts), func(p string) bool { return !slices.Contains(owned, p) })
		} else {
			r.Claims = append(r.Claims, systemClaim{Claim: *current, Parts: owned})
		}
	}
	r.Claims = append(r.Claims, next)
	return n.writeRuntime(systemClaimsFile, r)
}

// settleSystemClaim makes the parts of a confirmed generation those of c, its
// claim in host.json.
func (n *Native) settleSystemClaim(c *claim) error {
	r, err := n.readSystemClaims()
	if err != nil || c == nil {
		return err
	}
	for i, entry := range r.Claims {
		if entry.Claim == *c && entry.Applied != nil {
			r.Claims[i].Parts, r.Claims[i].Applied = entry.Applied, nil
			return n.writeRuntime(systemClaimsFile, r)
		}
	}
	return nil
}
