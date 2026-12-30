// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"time"
)

// breakoutLayout is one of the states the parent's rows can be in. Every write
// step is atomic, so there are no others, unless somebody else wrote.
type breakoutLayout int

const (
	// breakoutOldPorts: BREAKOUT_CFG and the ports of before the breakout,
	// possibly shut down.
	breakoutOldPorts breakoutLayout = iota
	// breakoutBetween: the old BREAKOUT_CFG and no port, or not all.
	breakoutBetween
	// breakoutNewPorts: BREAKOUT_CFG and the ports of the breakout, possibly
	// shut down by the rollback.
	breakoutNewPorts
)

// breakoutStop is the report of a rollback that found something it must not
// touch. The rollback is repeated, and goes on once that is gone.
func breakoutStop(c *breakoutChange, layout breakoutLayout, found, step string) error {
	before, after := strings.Join(breakoutPortNames(c.Before), ", "), strings.Join(breakoutPortNames(c.After), ", ")
	at := map[breakoutLayout]string{
		breakoutOldPorts: "the previous ports " + before + " are in CONFIG_DB",
		breakoutBetween:  "the previous ports " + before + " are not back yet",
		breakoutNewPorts: "the new ports " + after + " are still in place",
	}[layout]
	return fmt.Errorf("the rollback of the breakout of %s stopped: %s; %s, and this step changed nothing. %s; the rollback is retried", c.Request.Port, found, at, step)
}

// Restore puts the old ports back. It reads which of the three states
// CONFIG_DB is in and goes on from there, so it can be interrupted at any
// point and repeated. Before every write it checks what is there: it deletes
// only the ports, default rows and BREAKOUT_CFG that the breakout wrote, and
// stops with a report where somebody else changed them or refers to them.
//
// One attempt is short: the watchdog's process has little time, and is killed
// when it takes longer. What SONiC has not done by then is waited for by the
// next attempt, which the switchlet or the watchdog starts a few seconds later.
//
// The saved configuration is the network group's: it is restored after this
// group and saves again if the breakout was saved.
func (g *breakoutGroup) Restore(ctx context.Context, data []byte) error {
	point, err := decodeBreakoutRestorePoint(data)
	if err != nil {
		return err
	}
	ctx = context.WithValue(ctx, artifactRecoveryKey{}, true)
	progress, err := g.progress.load(point.ID)
	if err != nil {
		return err
	}
	m, c := g.m, &point.Change
	m.configMutex.Lock()
	m.txnBreakout = nil // Whatever happens, this breakout is not applied again.
	m.configMutex.Unlock()
	if !progress.Started {
		return g.checkNothingWritten(ctx, c, progress.Snapshot == "")
	}
	boot, err := m.breakoutBootID()
	if err != nil {
		return err
	}
	r := &breakoutRestore{m: m, c: c, point: point, progress: progress, store: g.progress, boot: boot}
	r.until = time.Now().Add(m.breakoutTimes().pass)
	if end, ok := ctx.Deadline(); ok && end.Add(-m.breakoutTimes().margin).Before(r.until) {
		r.until = end.Add(-m.breakoutTimes().margin)
	}
	// Each step leads to the next state. A state that comes back means that
	// somebody else writes the same rows.
	for range 2 * breakoutWriteRetries {
		db, _, err := m.readBreakoutDB(ctx)
		if err != nil {
			return err
		}
		layout, err := r.layout(db)
		if err != nil {
			return err
		}
		switch layout {
		case breakoutNewPorts:
			err = r.deleteNewPorts(ctx)
		case breakoutBetween:
			err = r.addOldPorts(ctx, db)
		case breakoutOldPorts:
			if r.shutDown(db) || len(breakoutMissingDefaults(db, c.Defaults.Remove, c.Defaults.Lossless)) > 0 {
				err = r.startOldPorts(ctx)
				break
			}
			return r.finish(ctx, db)
		}
		if err != nil {
			return err
		}
	}
	return fmt.Errorf("the rollback of the breakout of %s: %w", c.Request.Port, errBreakoutConfigBusy)
}

// checkNothingWritten is the restore of a breakout that never wrote. What
// somebody else changed since the snapshot is not its business. But if the
// ports are gone or the new mode is set, the breakout did write. If the
// progress file was lost, ports that are down or gone and default rows that are
// missing may be what the breakout did, so they are reported too.
func (g *breakoutGroup) checkNothingWritten(ctx context.Context, c *breakoutChange, lost bool) error {
	db, _, err := g.m.readBreakoutDB(ctx)
	if err != nil {
		return err
	}
	before := breakoutPortNames(c.Before)
	present := breakoutPortNames(breakoutTarget(db, &c.Platform))
	cfg := "BREAKOUT_CFG|" + c.Platform.Port
	if !reflect.DeepEqual(db[cfg], c.After[cfg]) && slices.ContainsFunc(before, func(name string) bool { return slices.Contains(present, name) }) {
		var found, steps, down, missing []string
		for _, name := range breakoutPortsUp(c.Before) {
			if row := db["PORT|"+name]; row != nil && row["admin_status"] != "up" {
				down = append(down, "PORT|"+name)
			}
		}
		for _, name := range before {
			if !slices.Contains(present, name) {
				missing = append(missing, "PORT|"+name)
			}
		}
		missing = append(missing, breakoutDefaultNames(breakoutMissingDefaults(db, c.Defaults.Remove, c.Defaults.Lossless))...)
		if len(down) > 0 {
			ports := strings.Join(down, ", ")
			found, steps = append(found, ports+" was admin up before it and is not now"), append(steps, "Set admin_status of "+ports+" to up")
		}
		if len(missing) > 0 {
			rows := strings.Join(missing, ", ")
			found, steps = append(found, rows+" was there before it and is missing now"), append(steps, "Put "+rows+" back as in /etc/sonic/config_db.json")
		}
		if lost && len(found) > 0 {
			return fmt.Errorf("the rollback of the breakout of %s stopped: %s is lost, so it is not known what the breakout changed; %s; nothing was changed. %s; the rollback is retried", c.Request.Port, g.progress.path(), strings.Join(found, "; "), strings.Join(steps, ". "))
		}
		if err := g.progress.remove(); err != nil {
			return fmt.Errorf("the breakout of %s changed nothing, but %s could not be removed: %w", c.Request.Port, g.progress.path(), err)
		}
		return nil
	}
	return fmt.Errorf("the rollback of the breakout of %s stopped: %s says nothing of a change, but %s has the mode %q and the ports in CONFIG_DB are [%s]; nothing was changed. Put the ports %s, their default rows (their own fields of CABLE_LENGTH, and PORT_QOS_MAP, QUEUE, PFC_WD and the BUFFER tables) and BREAKOUT_CFG back as they are in /etc/sonic/config_db.json; the rollback is retried", c.Request.Port, g.progress.path(), cfg, breakoutMode(db, &c.Platform), strings.Join(present, ", "), strings.Join(before, ", "))
}

// breakoutRestore is one attempt of Restore.
type breakoutRestore struct {
	m        *SonicBackend
	c        *breakoutChange
	point    *breakoutRestorePoint
	progress breakoutProgress
	store    breakoutProgressStore
	boot     string
	// until is the end of this attempt. No wait goes on and no write starts
	// after it.
	until time.Time
}

// left is what is left of this attempt.
func (r *breakoutRestore) left() time.Duration { return max(time.Until(r.until), 0) }

// layout returns the state db is in, or an error that names the rows the
// restore must not touch.
func (r *breakoutRestore) layout(db vlanChangeDB) (breakoutLayout, error) {
	c, p := r.c, &r.c.Platform
	cfg := "BREAKOUT_CFG|" + p.Port
	present := breakoutPortNames(breakoutTarget(db, p))
	var layout breakoutLayout
	var rows vlanChangeDB
	switch {
	case reflect.DeepEqual(db[cfg], c.After[cfg]):
		layout, rows = breakoutNewPorts, c.After
	case !reflect.DeepEqual(db[cfg], c.Before[cfg]):
		return 0, fmt.Errorf("the rollback of the breakout of %s stopped: %s is neither %s nor %s; nothing was changed. Set brkout_mode to the one that matches the ports in CONFIG_DB; the rollback is retried", c.Request.Port, cfg, breakoutMode(c.Before, p), c.Request.Mode)
	case len(present) == len(breakoutPortNames(c.Before)):
		layout, rows = breakoutOldPorts, c.Before
	default:
		layout, rows = breakoutBetween, c.Before
	}
	foreign := breakoutForeignLanes(db, p)
	for _, name := range present {
		if rows["PORT|"+name] == nil || rows["PORT|"+name]["lanes"] != db["PORT|"+name]["lanes"] {
			foreign = append(foreign, "PORT|"+name)
		}
	}
	if len(foreign) > 0 {
		return 0, breakoutStop(c, layout, strings.Join(foreign, ", ")+" is on the lanes or has the name of a port of "+p.Port+", and the breakout did not write it", "Remove it")
	}
	return layout, nil
}

// shutDown reports whether an old port is still in the admin state the apply
// gave it.
func (r *breakoutRestore) shutDown(db vlanChangeDB) bool {
	for _, name := range breakoutPortNames(r.c.Before) {
		if db["PORT|"+name]["admin_status"] == "down" && r.c.Before["PORT|"+name]["admin_status"] != "down" {
			return true
		}
	}
	return false
}

// write is breakoutWrite for a step that starts in the state from. Another
// state is no error: the restore looks again.
func (r *breakoutRestore) write(ctx context.Context, from breakoutLayout, last []string, plan func(db vlanChangeDB) error) error {
	if r.left() == 0 {
		return fmt.Errorf("the rollback of the breakout of %s has no time left in this attempt, and goes on in the next one", r.c.Request.Port)
	}
	return r.m.breakoutWrite(ctx, last, func(db vlanChangeDB, _ *vlanAuthorityJournal) error {
		layout, err := r.layout(db)
		if err != nil || layout != from {
			return err
		}
		return plan(db)
	}, nil, nil)
}

// deleteNewPorts shuts the new ports down and deletes them with the default
// rows the breakout created, and sets BREAKOUT_CFG back.
func (r *breakoutRestore) deleteNewPorts(ctx context.Context) error {
	c, p := r.c, &r.c.Platform
	if err := r.recordOIDs(ctx); err != nil {
		return err
	}
	names := breakoutPortNames(c.After)
	ports := breakoutPortKeys(names)
	if err := r.write(ctx, breakoutNewPorts, ports, func(db vlanChangeDB) error {
		if _, err := r.ownRows(db); err != nil {
			return err
		}
		for _, key := range ports {
			if db[key] != nil {
				db[key]["admin_status"] = "down"
			}
		}
		return nil
	}); err != nil {
		return err
	}
	return r.write(ctx, breakoutNewPorts, append(ports, "BREAKOUT_CFG|"+p.Port), func(db vlanChangeDB) error {
		own, err := r.ownRows(db)
		if err != nil {
			return err
		}
		breakoutRemoveDefaults(db, own)
		for _, key := range ports {
			delete(db, key)
		}
		db["BREAKOUT_CFG|"+p.Port] = maps.Clone(c.Before["BREAKOUT_CFG|"+p.Port])
		return nil
	})
}

// ownRows returns the default rows that go with the new ports. It is an error
// when somebody else changed or uses these ports.
func (r *breakoutRestore) ownRows(db vlanChangeDB) (vlanChangeDB, error) {
	c, p := r.c, &r.c.Platform
	names := breakoutPortNames(c.After)
	own, found := breakoutOwnDefaults(breakoutDefaultScope(db, p), names, c.Defaults.Create, c.Defaults.Lossless)
	found = append(found, breakoutReferences(db, p, names, breakoutAliases(c.After, breakoutTarget(db, p)))...)
	if len(found) > 0 {
		return nil, breakoutStop(c, breakoutNewPorts, strings.Join(found, ", ")+" belongs to a port the rollback has to delete, and the breakout did not write it", "Remove or move it")
	}
	down := breakoutShutDown(c.After)
	var changed, back []string
	for _, key := range breakoutPortKeys(names) {
		row := db[key]
		if row == nil || maps.Equal(row, c.After[key]) || maps.Equal(row, down[key]) {
			continue
		}
		var values []string
		for _, field := range slices.Sorted(maps.Keys(mergeRows(row, c.After[key]))) {
			want, ok := c.After[key][field]
			switch {
			case !ok:
				values = append(values, "remove "+field)
			case row[field] != want && (field != "admin_status" || row[field] != "down"):
				values = append(values, fmt.Sprintf("%s=%q", field, want))
			}
		}
		changed, back = append(changed, key), append(back, key+" "+strings.Join(values, " "))
	}
	if len(changed) > 0 {
		return nil, breakoutStop(c, breakoutNewPorts, strings.Join(changed, ", ")+" was changed after the breakout, and the rollback has to delete it", "Undo that change ("+strings.Join(back, "; ")+")")
	}
	if found := breakoutForeignOldDefaults(db, own, c); len(found) > 0 {
		return nil, breakoutStop(c, breakoutNewPorts, strings.Join(found, ", ")+" has other content than before the breakout", "Remove it")
	}
	return own, nil
}

// breakoutForeignOldDefaults lists the default rows of the old ports that the
// rollback could not put back, once the rows own are gone, because somebody
// else wrote others.
func breakoutForeignOldDefaults(db, own vlanChangeDB, c *breakoutChange) []string {
	rest := cloneVLANChangeDB(db)
	breakoutRemoveDefaults(rest, own)
	return breakoutPresentDefaults(rest, c.Defaults.Remove, c.Defaults.Lossless)
}

func mergeTargets(a, b vlanChangeDB) vlanChangeDB {
	out := maps.Clone(a)
	maps.Copy(out, b)
	return out
}

func mergeRows(a, b map[string]string) map[string]string {
	out := maps.Clone(a)
	maps.Copy(out, b)
	return out
}

// recordOIDs stores the OIDs of the new ports before the first write of the
// rollback. A port that was added a moment ago has none yet, so it waits for
// them a little, and leaves time in this attempt for the write that needs
// them. Without one, the removal is checked by the port's name.
func (r *breakoutRestore) recordOIDs(ctx context.Context) error {
	names := breakoutPortNames(r.c.After)
	oids := map[string]string{}
	if r.progress.BootID == r.boot {
		maps.Copy(oids, r.progress.OIDs)
	}
	err := r.m.breakoutPoll(ctx, min(r.m.breakoutTimes().oids, r.left()/2), func() (bool, error) {
		now, err := r.m.breakoutPortOIDs(ctx, names)
		if err != nil {
			return false, err
		}
		for name, oid := range now {
			// The entry of the old port of the same name, which SONiC has
			// already removed, says nothing about the new one.
			if r.point.BootID != r.boot || r.c.OIDs[name] != oid {
				oids[name] = oid
			}
		}
		return len(oids) == len(names), nil
	})
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil && !errors.Is(err, errBreakoutPollLimit) {
		return fmt.Errorf("the rollback of the breakout of %s cannot read the port OIDs from COUNTERS_DB; the new ports are still in place: %w", r.c.Request.Port, err)
	}
	if r.progress.BootID == r.boot && maps.Equal(r.progress.OIDs, oids) {
		return nil
	}
	r.progress.BootID, r.progress.OIDs = r.boot, oids
	if err := r.store.store(r.progress); err != nil {
		return fmt.Errorf("the rollback of the breakout of %s cannot store the port OIDs in %s; the new ports are still in place: %w", r.c.Request.Port, r.store.path(), err)
	}
	return nil
}

// addOldPorts waits until SONiC has removed the ports of both layouts that are
// not in CONFIG_DB, and adds the old ports with their default rows. A port of
// neither layout is not waited for: the breakout cannot have added it.
func (r *breakoutRestore) addOldPorts(ctx context.Context, db vlanChangeDB) error {
	c, p := r.c, &r.c.Platform
	var gone []string
	for _, name := range breakoutPortNames(mergeTargets(c.Before, c.After)) {
		if db["PORT|"+name] == nil {
			gone = append(gone, name)
		}
	}
	if err := r.m.waitBreakoutRemoval(ctx, p, gone, r.removedOIDs(), r.left()); err != nil {
		if now, _, rerr := r.m.readBreakoutDB(ctx); rerr == nil {
			db = now
		}
		return r.removalReport(db, gone, err)
	}
	return r.write(ctx, breakoutBetween, breakoutAddOrder(c.Before, c.Defaults.Remove), func(db vlanChangeDB) error {
		if found := breakoutPresentDefaults(db, c.Defaults.Remove, c.Defaults.Lossless); len(found) > 0 {
			return breakoutStop(c, breakoutBetween, strings.Join(found, ", ")+" has other content than before the breakout", "Remove it")
		}
		// buffermgrd may have written rows for ports that are gone.
		var others []string
		for _, name := range gone {
			if c.Before["PORT|"+name] == nil {
				others = append(others, name)
			}
		}
		leftover, _ := breakoutOwnDefaults(breakoutDefaultScope(db, p), others, nil, c.Defaults.Lossless)
		breakoutRemoveDefaults(db, leftover)
		breakoutAddDefaults(db, c.Defaults.Remove)
		for _, name := range breakoutPortNames(c.Before) {
			if db["PORT|"+name] == nil {
				db["PORT|"+name] = maps.Clone(c.Before["PORT|"+name])
			}
		}
		return nil
	})
}

// removedOIDs returns the OIDs the ports had before the apply or the rollback
// deleted them. OIDs from another boot are left out: they may be anything by
// now.
func (r *breakoutRestore) removedOIDs() map[string][]string {
	out := map[string][]string{}
	add := func(boot string, oids map[string]string) {
		if boot != r.boot {
			return
		}
		for name, oid := range oids {
			if !slices.Contains(out[name], oid) {
				out[name] = append(out[name], oid)
			}
		}
	}
	add(r.point.BootID, r.c.OIDs)
	add(r.progress.BootID, r.progress.OIDs)
	return out
}

// removalReport names, next to the ports SONiC did not remove, the rows that
// may be what holds them.
func (r *breakoutRestore) removalReport(db vlanChangeDB, gone []string, err error) error {
	c, p := r.c, &r.c.Platform
	refs := breakoutReferences(db, p, gone, breakoutAliases(c.Before, c.After))
	_, foreign := breakoutOwnDefaults(breakoutDefaultScope(db, p), gone, nil, c.Defaults.Lossless)
	hint := "Check that swss and orchagent run (docker ps; orchagent in the syslog)"
	if refs = append(refs, foreign...); len(refs) > 0 {
		hint += " and whether " + strings.Join(refs, ", ") + " holds the ports"
	}
	return fmt.Errorf("the rollback of the breakout of %s waits: %w; the previous ports %s can be added back only then. %s; the rollback is retried. %s", c.Request.Port, err, strings.Join(breakoutPortNames(c.Before), ", "), hint, r.wayOut())
}

// wayOut is what ends a wait for SONiC that does not end by itself. Both start
// SONiC's port handling anew, with nothing left of the ports it is stuck with.
func (r *breakoutRestore) wayOut() string {
	p := &r.c.Platform
	if data, err := r.m.savedConfigFile(); err == nil {
		if saved, err := breakoutSavedRows(data); err == nil && breakoutConfigMatches(saved, p, breakoutMode(r.c.Before, p)) == nil {
			return "If it does not go on, reboot the switch: /etc/sonic/config_db.json has the previous ports, and SONiC starts with them. A reboot also drops every other change of CONFIG_DB on the switch that is not saved: compare CONFIG_DB with that file first, and do not run config save, which would save the unfinished breakout"
		}
	}
	return "If it does not go on, restart swss (systemctl restart swss), which interrupts all traffic. Do not reboot: /etc/sonic/config_db.json does not have the previous ports or cannot be read"
}

// startOldPorts gives the old ports their admin state back, and adds the
// default rows that are missing: somebody may have put the ports back by hand
// while the rollback waited, without them. It changes nothing else.
func (r *breakoutRestore) startOldPorts(ctx context.Context) error {
	ports := breakoutPortKeys(breakoutPortNames(r.c.Before))
	return r.write(ctx, breakoutOldPorts, ports, func(db vlanChangeDB) error {
		breakoutAddDefaults(db, breakoutMissingDefaults(db, r.c.Defaults.Remove, r.c.Defaults.Lossless))
		for _, key := range ports {
			state, ok := r.c.Before[key]["admin_status"]
			switch {
			case db[key]["admin_status"] != "down":
			case ok:
				db[key]["admin_status"] = state
			default:
				delete(db[key], "admin_status")
			}
		}
		return nil
	})
}

// finish checks that the old layout is back and that SONiC runs it.
func (r *breakoutRestore) finish(ctx context.Context, db vlanChangeDB) error {
	c, p := r.c, &r.c.Platform
	if err := breakoutConfigMatches(db, p, breakoutMode(c.Before, p)); err != nil {
		return breakoutStop(c, breakoutOldPorts, err.Error()+", as somebody else changed it", "Set it back as it is in /etc/sonic/config_db.json")
	}
	if err := r.m.waitBreakoutRuntime(ctx, p, breakoutTarget(db, p), r.left()); err != nil {
		return fmt.Errorf("the rollback of the breakout of %s put the previous ports %s back in CONFIG_DB, and waits: %w. Check that swss and orchagent run (docker ps; orchagent in the syslog); the rollback is retried. %s", c.Request.Port, strings.Join(breakoutPortNames(c.Before), ", "), err, r.wayOut())
	}
	if err := r.store.remove(); err != nil {
		return fmt.Errorf("the breakout of %s is rolled back, but %s could not be removed: %w", c.Request.Port, r.store.path(), err)
	}
	return nil
}
