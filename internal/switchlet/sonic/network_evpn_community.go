// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"log"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn"
)

// Older switchlets set evpnCommunityField to evpnCommunityValue in the row of
// an EVPN peer. SONiC writes a line for it into the configuration that the bgp
// container loads at its start, which FRR does not know in the EVPN address
// family: after a restart the EVPN route maps are on the IPv4 session.
const (
	evpnCommunityField = "send_community"
	evpnCommunityValue = "extended"
)

var evpnCommunityFields = map[string]string{evpnCommunityField: evpnCommunityValue}

// networkCleanup takes fields that a switchlet wrote out of a row while the
// object of the entry stays: evpnCommunityField of an EVPN peer, and the BGP
// timers of a peer whose BFD is turned off (planBFDTimersCleanup).
type networkCleanup struct {
	// Key is the row, and Fields are the fields with the values that the
	// switchlet wrote.
	Key    string
	Fields map[string]string
	// Remove: the fields are in CONFIG_DB and are removed. Otherwise somebody
	// deleted them already, and only the journal forgets them.
	Remove bool
	// Only: the entry changes nothing else.
	Only bool
}

// planEVPNCommunityCleanup returns the cleanup that record needs, or nil.
//
// The field is removed only if the journal records that a switchlet wrote it
// and CONFIG_DB still holds that value; anything else is foreign. It stays, too,
// if the peer's IPv4 row has a send_community, which no switchlet writes:
// frrcfgd's command for the removal is not known in the EVPN address family
// either, and FRR applies it to the IPv4 session, over that value.
//
// That is checked before the removal only. If somebody sets send_community on
// the IPv4 row before the generation is confirmed, and it is rolled back, the
// field that comes back makes frrcfgd override that value in FRR. CONFIG_DB is
// right then, and FRR follows it again after a restart of bgp.
//
// It starts only inside a transaction, which can roll it back. A pending write
// is finished as it was planned.
func planEVPNCommunityCleanup(ctx context.Context, db vlanChangeDB, record *networkRecord) *networkCleanup {
	if record == nil || record.Kind != "EVPNPeer" {
		return nil
	}
	for key, fields := range record.Fields {
		if !strings.HasPrefix(key, bgpNeighborAFTable) || fields[evpnCommunityField] != evpnCommunityValue {
			continue
		}
		if p := record.Pending; p != nil {
			if _, kept := p.After[key][evpnCommunityField]; kept {
				return nil
			}
		} else if !txn.IsWithin(ctx) {
			return nil
		}
		value, exists := db[key][evpnCommunityField]
		if !exists {
			return &networkCleanup{Key: key, Fields: evpnCommunityFields}
		}
		if value != evpnCommunityValue || record.Owned[key][evpnCommunityField] != evpnCommunityValue {
			return nil
		}
		ipv4 := strings.TrimSuffix(key, evpnAF) + "ipv4_unicast"
		if _, foreign := db[ipv4][evpnCommunityField]; foreign && record.Pending == nil {
			log.Printf("%s keeps %s=%s of an older switchlet, because removing it would override the %s of %s in FRR; remove that one first if nothing needs it", key, evpnCommunityField, evpnCommunityValue, evpnCommunityField, ipv4)
			return nil
		}
		return &networkCleanup{Key: key, Fields: evpnCommunityFields, Remove: true}
	}
	return nil
}

// logUnrecordedEVPNCommunity logs a field that looks like that of an older
// switchlet but stays in the row of the plan's EVPN peer, because the journal
// does not record that a switchlet wrote it: for example if the journal was
// lost, or an older config_db.json was loaded.
func logUnrecordedEVPNCommunity(ctx context.Context, p *networkPlan, record *networkRecord) {
	if !strings.HasPrefix(p.Identity, "EVPNPeer|") || !txn.IsWithin(ctx) {
		return
	}
	for key, fields := range p.Desired {
		if !strings.HasPrefix(key, bgpNeighborAFTable) || fields[evpnCommunityField] != evpnCommunityValue {
			continue
		}
		if record != nil && record.Owned[key][evpnCommunityField] == evpnCommunityValue {
			continue
		}
		log.Printf("%s keeps %s=%s, because the journal does not record that a switchlet wrote it; a restart of bgp with it can lose the underlay routes: if nothing needs it, delete it with sonic-db-cli CONFIG_DB HDEL '%s' %s and change the SwitchConfig", key, evpnCommunityField, evpnCommunityValue, key, evpnCommunityField)
	}
}

// text returns the fields as "field=value field=value".
func (c *networkCleanup) text() string {
	out := make([]string, 0, len(c.Fields))
	for _, field := range slices.Sorted(maps.Keys(c.Fields)) {
		out = append(out, field+"="+c.Fields[field])
	}
	return strings.Join(out, " ")
}

// drops reports whether the cleanup gives up this field.
func (c *networkCleanup) drops(key, field string) bool {
	if c == nil || key != c.Key {
		return false
	}
	_, ok := c.Fields[field]
	return ok
}

// without returns db as it is after the cleanup. db is not changed. A value
// that no switchlet wrote stays, so that the checks see it.
func (c *networkCleanup) without(db vlanChangeDB) vlanChangeDB {
	if c == nil || db[c.Key] == nil {
		return db
	}
	out := maps.Clone(db)
	out[c.Key] = maps.Clone(db[c.Key])
	maps.DeleteFunc(out[c.Key], func(field, value string) bool {
		written, ok := c.Fields[field]
		return ok && value == written
	})
	return out
}

// before returns the rows before a write with the fields that it removes, for
// the compare-and-swap. The pending journal record does not hold the fields:
// its owned fields already say that it goes, and the rollback watchdog of an
// older release, which must be able to roll the generation back, refuses a
// journal with a removal.
func (c *networkCleanup) before(rows vlanChangeDB) vlanChangeDB {
	if c == nil || !c.Remove {
		return rows
	}
	out := maps.Clone(rows)
	row := maps.Clone(rows[c.Key])
	if row == nil {
		row = map[string]string{}
	}
	maps.Copy(row, c.Fields)
	out[c.Key] = row
	return out
}

// attach binds the cleanup to the plan of its entry, made for db without the
// field.
func (c *networkCleanup) attach(p *networkPlan, record *networkRecord, db vlanChangeDB) {
	if c == nil {
		return
	}
	c.Only = reflect.DeepEqual(c.without(record.Fields), p.Desired) && networkSubset(db, p.Desired)
	p.Cleanup = c
}

// only reports whether the cleanup is all that its entry changes. Such a write
// needs no preflight, like an entry that is only saved again: removing the
// field depends on none of what a preflight checks, for example a link that is
// up, and a failed check would roll back and latch a generation that is
// otherwise fine.
func (c *networkCleanup) only() bool { return c != nil && c.Only }

// evpnRecordedFields returns the fields that the record of an EVPN peer holds,
// without the field of an older switchlet if somebody deleted it from db. The
// other entries of a generation check that a peer is as its record says, and
// some of them come before the peer's own entry, which corrects the record.
func evpnRecordedFields(db vlanChangeDB, r *networkRecord) vlanChangeDB {
	for key := range r.Fields {
		if !strings.HasPrefix(key, bgpNeighborAFTable) || db[key] == nil {
			continue
		}
		if _, exists := db[key][evpnCommunityField]; !exists {
			return (&networkCleanup{Key: key, Fields: evpnCommunityFields}).without(r.Fields)
		}
	}
	return r.Fields
}
