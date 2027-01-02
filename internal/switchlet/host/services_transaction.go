// SPDX-License-Identifier: Apache-2.0
package host

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn"
)

// ServicesTableGroup is the table group of the syslog servers, the DNS servers
// and the time zone. It is a group of its own, and only the generations with
// one of them have it: a rollback watchdog of an earlier release, which cannot
// restore them, then refuses the generation before anything is written, and
// still guards the ones without them. The claim is in the system group's
// snapshot, so a plan with this group also has that one.
const ServicesTableGroup = "system-services"

// WritesServices reports whether q writes the tables of ServicesTableGroup.
func WritesServices(q Request) bool { return q.System != nil && hasServices(*q.System) }

// servicesSnapshot is the restore point of the group: its rows, and what the
// switch ran, which can differ from them.
type servicesSnapshot struct {
	Version int           `json:"version"`
	Rows    Database      `json:"rows"`
	Running servicesState `json:"running"`
}

const servicesSnapshotVersion = 1

type servicesGroup struct{ hostGroup }

func (g *servicesGroup) Snapshot(ctx context.Context) ([]byte, error) {
	var out []byte
	err := g.n.transactionLocks(ctx, func(locked context.Context) error {
		db, err := g.n.Load(locked)
		if err != nil {
			return fmt.Errorf("read the host tables: %w", err)
		}
		state, err := g.n.probeServices(locked, "")
		if err != nil {
			return err
		}
		out, err = json.Marshal(servicesSnapshot{Version: servicesSnapshotVersion, Rows: writableRows(db, g.tables()), Running: state})
		return err
	})
	return out, err
}

func (g *servicesGroup) Persist(ctx context.Context) error { return g.persistRows(ctx) }

// Restore puts the rows back and waits until the switch runs what it ran. The
// state of the switch says what is left to do, so a restore that stopped
// anywhere can start again.
//
// hostcfgd ignores a removed timezone field, and a switch can have run a zone
// that differs from its row: the zone is then set here.
func (g *servicesGroup) Restore(ctx context.Context, data []byte) error {
	var snap servicesSnapshot
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(&snap); err != nil || snap.Version != servicesSnapshotVersion || snap.Rows == nil {
		return fmt.Errorf("invalid %s snapshot", g.Name())
	}
	return g.n.transactionLocks(ctx, func(locked context.Context) error {
		db, err := g.n.Load(locked)
		if err != nil {
			return err
		}
		changed := !rowsEqual(db, snap.Rows, g.tables())
		if err := g.restoreRows(locked, snap.Rows, g.tables()); err != nil {
			return err
		}
		if db, err = g.n.Load(locked); err != nil {
			return err
		}
		if !rowsEqual(db, snap.Rows, g.tables()) {
			return fmt.Errorf("%s restore not verified in CONFIG_DB", g.Name())
		}
		// The rows are back. What the switch still has to do holds up no
		// other table group.
		if err := g.restoreRunning(locked, &snap, db, changed); err != nil {
			return fmt.Errorf("%w: %w", txn.ErrRestartOwed, err)
		}
		return nil
	})
}

// syslogRestored reports whether the switch forwards as it did before the
// generation. SONiC renders the restored rows in db with the switch's severity
// of now, and not a severity that somebody had set by hand in the file, so a
// severity that follows the rows is restored too: waiting for the old one would
// never end.
func syslogRestored(was, now []forwarder, db Database) bool {
	if !sameSet(forwarderKeys(now), forwarderKeys(was)) {
		return false
	}
	known := map[forwarder]bool{}
	for _, f := range was {
		known[f.normalized()] = true
	}
	for address := range db[syslogTable] {
		known[renderedRow(address, db)] = true
	}
	return !slices.ContainsFunc(now, func(f forwarder) bool { return !known[f.normalized()] })
}

// db has the restored rows. written says that this restore wrote rows, so that hostcfgd may still be busy.
func (g *servicesGroup) restoreRunning(ctx context.Context, snap *servicesSnapshot, db Database, written bool) error {
	was := snap.Running
	pending := func(ctx context.Context) ([]string, error) {
		state, err := g.n.probeServices(ctx, was.Zone)
		if err != nil {
			return nil, err
		}
		var out []string
		if !syslogRestored(was.Forwarders, state.Forwarders, db) || (was.Loaded && !state.Loaded) {
			out = append(out, syslogPart)
		}
		if !sameSet(state.Nameservers, was.Nameservers) {
			out = append(out, dnsPart)
		}
		// A zone that could not be told is never changed (admitServices).
		if was.Zone != "" && !state.ZoneRuns && state.Zone != was.Zone {
			out = append(out, timeZonePart)
		}
		return out, nil
	}
	left, err := g.n.awaitServices(ctx, written, pending)
	if err != nil || len(left) == 0 {
		return err
	}
	nudged := g.n.nudgeServices(ctx, left, was.Zone)
	dns := slices.Contains(left, dnsPart)
	if left, err = g.n.awaitServices(ctx, false, func(ctx context.Context) ([]string, error) {
		parts, err := pending(ctx)
		// Without rows the servers come from DHCP, and a lease can have
		// changed meanwhile: resolv-config ran on the restored rows then.
		if dns && nudged == nil && len(snap.Rows[dnsTable]) == 0 {
			parts = slices.DeleteFunc(parts, func(p string) bool { return p == dnsPart })
		}
		return parts, err
	}); err != nil || len(left) == 0 {
		return err
	}
	return errors.Join(fmt.Errorf("%w: the restored settings are in CONFIG_DB, but the switch does not run %s as before the generation. This is repeated until it does; if it does not, run `systemctl restart rsyslog-config resolv-config` on the switch, and set the time zone %s with `timedatectl set-timezone`", ErrServices, describeServices(left), was.Zone), nudged)
}
