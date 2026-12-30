// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/vishvananda/netlink"
)

// The write steps of a port breakout. They follow ConfigMgmtDPB.breakOutPort
// of sonic-utilities 202511 (config/config_mgmt.py) and the breakout command
// around it (config/main.py):
//
//  1. read the port OIDs (COUNTERS_DB COUNTERS_PORT_NAME_MAP) of the ports to
//     delete;
//  2. admin_status down on every port to delete;
//  3. delete the PORT rows (with -f, also what refers to them; the switchlet
//     deletes only the per-port defaults, see breakout_deps.go);
//  4. wait up to 60 s until orchagent has removed every deleted port from
//     ASIC_DB;
//  5. add the new PORT rows; then the CLI sets BREAKOUT_CFG.
//
// Different here: every step is one atomic compare-and-swap of CONFIG_DB. So
// the parent's rows are always in one of three states: the old layout, no
// port at all, or the new layout. BREAKOUT_CFG is part of the add, and the
// wait also covers APPL_DB, STATE_DB and the kernel.

// breakoutTiming are the waits of a breakout.
type breakoutTiming struct {
	// poll is the time between two looks at the runtime state.
	poll time.Duration
	// stop is how long SONiC may take to shut the old ports down.
	stop time.Duration
	// removal is how long orchagent may take to remove the deleted ports
	// (MAX_WAIT of ConfigMgmtDPB.breakOutPort).
	removal time.Duration
	// remind is how long portmgrd may take to act on a deleted PORT row before
	// it is told again (remindBreakoutRemoval).
	remind time.Duration
	// converge is how long SONiC may take to run the added ports.
	converge time.Duration
	// oids is how long a rollback waits for the OIDs of ports that were
	// added just before it.
	oids time.Duration
	// pass is how long one attempt of a rollback lasts. margin is what it
	// leaves of the time its caller has, so that no write is cut off. The
	// watchdog's process has 40 s (cmd/host-recovery), of which it may wait
	// 20 s for the journal lock.
	pass, margin time.Duration
}

var defaultBreakoutTiming = breakoutTiming{poll: 200 * time.Millisecond, stop: 20 * time.Second, removal: 60 * time.Second, remind: 5 * time.Second, converge: 30 * time.Second, oids: 10 * time.Second, pass: 25 * time.Second, margin: 5 * time.Second}

// breakoutWriteRetries is how often a step starts again because CONFIG_DB
// changed between its checks and its write.
const breakoutWriteRetries = 5

var errBreakoutConfigBusy = errors.New("CONFIG_DB kept changing between the checks and the write")

func (m *SonicBackend) breakoutTimes() breakoutTiming {
	if m.breakoutTiming != nil {
		return *m.breakoutTiming
	}
	return defaultBreakoutTiming
}

// breakoutPortKeys returns the PORT keys of names in the order of their
// numbers.
func breakoutPortKeys(names []string) []string {
	keys := make([]string, 0, len(names))
	for _, name := range names {
		keys = append(keys, "PORT|"+name)
	}
	slices.SortFunc(keys, func(a, b string) int {
		x, _ := ethernetNumber(strings.TrimPrefix(a, "PORT|"))
		y, _ := ethernetNumber(strings.TrimPrefix(b, "PORT|"))
		return x - y
	})
	return keys
}

// breakoutPortNames returns the names of the PORT rows in target.
func breakoutPortNames(target vlanChangeDB) []string {
	var names []string
	for key := range target {
		if name, ok := strings.CutPrefix(key, "PORT|"); ok {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

// breakoutCableRow reports a row that holds one field per port, of which only
// the fields of the parent's ports belong to a breakout.
func breakoutCableRow(key string) bool { return strings.HasPrefix(key, "CABLE_LENGTH|") }

// breakoutRemoveDefaults deletes the default rows from db; of a CABLE_LENGTH
// row only the listed fields.
func breakoutRemoveDefaults(db, defaults vlanChangeDB) {
	for key, fields := range defaults {
		if !breakoutCableRow(key) {
			delete(db, key)
			continue
		}
		for field := range fields {
			delete(db[key], field)
		}
		if len(db[key]) == 0 {
			delete(db, key)
		}
	}
}

// breakoutAddDefaults adds the default rows to db; of a CABLE_LENGTH row only
// the listed fields.
func breakoutAddDefaults(db, defaults vlanChangeDB) {
	for key, fields := range defaults {
		if !breakoutCableRow(key) || db[key] == nil {
			db[key] = maps.Clone(fields)
			continue
		}
		maps.Copy(db[key], fields)
	}
}

// breakoutShutDown returns the PORT rows of target with admin_status down.
func breakoutShutDown(target vlanChangeDB) vlanChangeDB {
	out := cloneVLANChangeDB(target)
	for key, fields := range out {
		if strings.HasPrefix(key, "PORT|") {
			fields["admin_status"] = "down"
		}
	}
	return out
}

// breakoutReplace writes after over before in one atomic CONFIG_DB write, if
// CONFIG_DB is still the snapshot raw. Both are the whole CONFIG_DB; only the
// fields that differ are written. last are the keys written last, in that
// order; every other row goes before them. It reports whether the write was
// done; with an error that is not known.
func (m *SonicBackend) breakoutReplace(ctx context.Context, raw string, before, after vlanChangeDB, last []string) (bool, error) {
	type delta struct {
		Key    string            `json:"key"`
		Remove []string          `json:"remove"`
		Set    map[string]string `json:"set"`
	}
	keys := changedKeys(before, after)
	slices.SortStableFunc(keys, func(a, b string) int { return slices.Index(last, a) - slices.Index(last, b) })
	changes := make([]delta, 0, len(keys))
	for _, key := range keys {
		d := delta{Key: key, Remove: []string{}, Set: map[string]string{}}
		for _, field := range slices.Sorted(maps.Keys(before[key])) {
			if _, ok := after[key][field]; !ok {
				d.Remove = append(d.Remove, field)
			}
		}
		for field, value := range after[key] {
			if old, ok := before[key][field]; !ok || old != value {
				d.Set[field] = value
			}
		}
		changes = append(changes, d)
	}
	data, err := json.Marshal(changes)
	if err != nil {
		return false, err
	}
	cmd := &vlanCommand{redis.NewCmd(ctx, "eval", vlanChangeCASScript, 0, raw, string(data))}
	if err := m.breakoutDB("CONFIG_DB").Process(ctx, cmd); err != nil {
		return false, fmt.Errorf("CONFIG_DB write outcome unknown: %w", err)
	}
	n, err := cmd.Int64()
	return n == 1, err
}

// breakoutHasPort reports whether fields, the row of a port in APPL_DB or
// STATE_DB, mean that SONiC has the port. The key alone means nothing: xcvrd
// writes the media settings and NPU_SI_SETTINGS_SYNC_STATUS to both rows, also
// after portsyncd deleted them, and never deletes them. Only portsyncd writes
// lanes (APPL_DB) and state=ok (STATE_DB).
func breakoutHasPort(db string, fields map[string]string) bool {
	if db == "STATE_DB" {
		return fields["state"] == "ok"
	}
	return fields["lanes"] != ""
}

// breakoutOIDReused reports whether the port object fields with the number oid
// in ASIC_DB is another port than name. Every cold start of swss flushes
// ASIC_DB with the counter of the numbers, so a recorded OID can come back for
// any port. The object's lanes tell. An object without them is one syncd found
// at its start; COUNTERS_PORT_NAME_MAP has the port it became.
func (m *SonicBackend) breakoutOIDReused(ctx context.Context, p *breakoutPlatform, name, oid string, fields map[string]string) (bool, error) {
	if _, list, ok := strings.Cut(fields["SAI_PORT_ATTR_HW_LANE_LIST"], ":"); ok && list != "" {
		lanes, _ := breakoutLanes(p.Lanes)
		for lane := range strings.SplitSeq(list, ",") {
			if lanes[lane] {
				return false, nil
			}
		}
		return true, nil
	}
	ports, err := m.breakoutDB("COUNTERS_DB").HGetAll(ctx, "COUNTERS_PORT_NAME_MAP").Result()
	if err != nil {
		return false, err
	}
	for other, assigned := range ports {
		if other != name && assigned == oid {
			return true, nil
		}
	}
	return false, nil
}

// breakoutRemains lists where the ports names of p still exist: ASIC_DB (by
// their OIDs), APPL_DB, STATE_DB and the kernel. The host interface goes after
// the port object. A port added again under the same name must not meet the old
// netdev: orchagent cannot create its host interface then, and aborts when it
// later removes a port without one.
func (m *SonicBackend) breakoutRemains(ctx context.Context, p *breakoutPlatform, names []string, oids map[string][]string) ([]string, error) {
	var remain []string
	for _, name := range names {
		for _, oid := range oids[name] {
			fields, err := m.breakoutDB("ASIC_DB").HGetAll(ctx, "ASIC_STATE:SAI_OBJECT_TYPE_PORT:"+oid).Result()
			if err != nil {
				return nil, err
			}
			if len(fields) == 0 {
				continue
			}
			reused, err := m.breakoutOIDReused(ctx, p, name, oid, fields)
			if err != nil {
				return nil, err
			}
			if !reused {
				remain = append(remain, fmt.Sprintf("%s in ASIC_DB (%s)", name, oid))
			}
		}
		for _, at := range []struct{ db, key string }{{"APPL_DB", "PORT_TABLE:" + name}, {"STATE_DB", "PORT_TABLE|" + name}} {
			fields, err := m.breakoutDB(at.db).HGetAll(ctx, at.key).Result()
			if err != nil {
				return nil, err
			}
			if breakoutHasPort(at.db, fields) {
				remain = append(remain, fmt.Sprintf("%s in %s", name, at.db))
			}
		}
		if _, err := m.getLinkByName(name); err == nil {
			remain = append(remain, name+" in the kernel")
		} else if notFound := (netlink.LinkNotFoundError{}); !errors.As(err, &notFound) {
			return nil, fmt.Errorf("kernel link %s: %w", name, err)
		}
	}
	return remain, nil
}

// portmgrdDefaultMTU is the MTU portmgrd gives a port without one
// (DEFAULT_MTU_STR in cfgmgr/portmgr.h of sonic-swss).
const portmgrdDefaultMTU = "9100"

// checkBreakoutStarted checks that SONiC has finished its start: the ports are
// initialized, and portmgrd, which has to remove them, has started. It can start
// some seconds after the ports are initialized. STATE_DB tells: it has the admin
// state and the MTU of the netdev, and portmgrd sets both. The admin state is up
// also without a link. If all ports are down, only the MTU tells.
func (m *SonicBackend) checkBreakoutStarted(ctx context.Context, before vlanChangeDB) error {
	if m.verifyBreakoutRuntime != nil {
		return nil
	}
	n, err := m.breakoutDB("APPL_DB").Exists(ctx, "PORT_TABLE:PortInitDone").Result()
	if err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("SONiC has not finished initializing the ports (APPL_DB has no PORT_TABLE:PortInitDone)")
	}
	if up := breakoutPortsUp(before); len(up) > 0 {
		for _, name := range up {
			state, err := m.breakoutDB("STATE_DB").HGet(ctx, "PORT_TABLE|"+name, "admin_status").Result()
			if err != nil && !errors.Is(err, redis.Nil) {
				return err
			}
			if state != "up" {
				return fmt.Errorf("portmgrd has not set %s up: STATE_DB PORT_TABLE|%s has admin_status %q. Check that portmgrd runs (docker exec swss supervisorctl status). If it does, somebody set the netdev down, which portmgrd does not correct: run config interface startup %s", name, name, state, name)
			}
		}
		return nil
	}
	for _, name := range breakoutPortNames(before) {
		want, hint := before["PORT|"+name]["mtu"], ""
		if want == "" {
			want = portmgrdDefaultMTU
			hint = fmt.Sprintf(". CONFIG_DB PORT|%s has no mtu. If it was removed, portmgrd keeps the previous one: set mtu in PORT|%s", name, name)
		}
		mtu, err := m.breakoutDB("STATE_DB").HGet(ctx, "PORT_TABLE|"+name, "mtu").Result()
		if err != nil && !errors.Is(err, redis.Nil) {
			return err
		}
		if mtu != want {
			return fmt.Errorf("portmgrd has not configured %s: STATE_DB PORT_TABLE|%s has mtu %q, not %q. Check that portmgrd runs (docker exec swss supervisorctl status)%s", name, name, mtu, want, hint)
		}
	}
	return nil
}

// breakoutPortsUp returns the names of the ports of target that are admin up.
func breakoutPortsUp(target vlanChangeDB) []string {
	return slices.DeleteFunc(breakoutPortNames(target), func(name string) bool {
		return target["PORT|"+name]["admin_status"] != "up"
	})
}

// breakoutAwaitShutdown waits until APPL_DB has the old ports that were up as
// admin down. portmgrd wrote that, and orchagent took it from its queue. So
// portmgrd has subscribed to CONFIG_DB and will be told that the ports are
// deleted.
func (m *SonicBackend) breakoutAwaitShutdown(ctx context.Context, before vlanChangeDB) error {
	limit, start := m.breakoutTimes().stop, time.Now()
	if err := m.breakoutPoll(ctx, limit, func() (bool, error) {
		for _, name := range breakoutPortsUp(before) {
			state, err := m.breakoutDB("APPL_DB").HGet(ctx, "PORT_TABLE:"+name, "admin_status").Result()
			if err != nil && !errors.Is(err, redis.Nil) {
				return false, err
			}
			if state != "down" {
				return false, fmt.Errorf("APPL_DB PORT_TABLE:%s has admin_status %q, not \"down\"", name, state)
			}
		}
		return true, nil
	}); err != nil {
		return fmt.Errorf("SONiC has not shut the ports down within %s, so it would not remove them either: %w. Check that portmgrd and orchagent run (docker exec swss supervisorctl status)", breakoutWaited(ctx, start, limit), err)
	}
	return nil
}

// breakoutRemindScript repeats the notification of a deleted row. The row is
// never visible to anybody.
const breakoutRemindScript = `
if redis.call('EXISTS', KEYS[1]) == 1 then return 0 end
redis.call('HSET', KEYS[1], 'NULL', 'NULL')
return redis.call('DEL', KEYS[1])`

// remindBreakoutRemoval deletes the PORT rows of those ports names again that
// APPL_DB still has. portmgrd takes a port out of APPL_DB only when it is
// notified that the row was deleted, and it subscribes some seconds after
// orchagent has initialized the ports. A row deleted in between, soon after
// swss or the switch started, would leave the port in SONiC for good. portmgrd
// handles the notifications in order, so a port that is added later is safe.
func (m *SonicBackend) remindBreakoutRemoval(ctx context.Context, names []string) error {
	for _, name := range names {
		fields, err := m.breakoutDB("APPL_DB").HGetAll(ctx, "PORT_TABLE:"+name).Result()
		if err != nil {
			return err
		}
		if !breakoutHasPort("APPL_DB", fields) {
			continue
		}
		if err := m.breakoutDB("CONFIG_DB").Eval(ctx, breakoutRemindScript, []string{"PORT|" + name}).Err(); err != nil {
			return fmt.Errorf("repeat the deletion of PORT|%s: %w", name, err)
		}
	}
	return nil
}

// waitBreakoutRemoval waits until SONiC has removed the ports names of p, whose
// PORT rows are deleted.
func (m *SonicBackend) waitBreakoutRemoval(ctx context.Context, p *breakoutPlatform, names []string, oids map[string][]string, limit time.Duration) error {
	var last string
	start := time.Now()
	remind := m.breakoutTimes().remind
	next := time.Now().Add(remind)
	err := m.breakoutPoll(ctx, limit, func() (bool, error) {
		if time.Now().After(next) {
			if err := m.remindBreakoutRemoval(ctx, names); err != nil {
				return false, err
			}
			next = time.Now().Add(remind)
		}
		remain, err := m.breakoutRemains(ctx, p, names, oids)
		if err != nil {
			return false, err
		}
		last = strings.Join(remain, ", ")
		return last == "", nil
	})
	if err == nil {
		return nil
	}
	if last != "" {
		return fmt.Errorf("SONiC has not removed these ports within %s: %s", breakoutWaited(ctx, start, limit), last)
	}
	return fmt.Errorf("SONiC's removal of %s could not be checked within %s: %w", strings.Join(names, ", "), breakoutWaited(ctx, start, limit), err)
}

// waitBreakoutRuntime waits until SONiC runs exactly the ports of target.
func (m *SonicBackend) waitBreakoutRuntime(ctx context.Context, p *breakoutPlatform, target vlanChangeDB, limit time.Duration) error {
	start := time.Now()
	if err := m.breakoutPoll(ctx, limit, func() (bool, error) {
		return true, m.checkBreakoutRuntime(ctx, p, target)
	}); err != nil {
		return fmt.Errorf("SONiC does not run the ports of CONFIG_DB within %s: %w", breakoutWaited(ctx, start, limit), err)
	}
	return nil
}

// breakoutWaited is how long a wait that began at start lasted, for its report:
// limit, or less if the time of the caller ended first.
func breakoutWaited(ctx context.Context, start time.Time, limit time.Duration) time.Duration {
	if ctx.Err() != nil {
		limit = min(limit, time.Since(start))
	}
	return limit.Round(time.Millisecond)
}

var errBreakoutPollLimit = errors.New("time limit reached")

// breakoutPoll calls done until it reports true without an error, for at most
// limit. Then it returns the last error.
func (m *SonicBackend) breakoutPoll(ctx context.Context, limit time.Duration, done func() (bool, error)) error {
	end := time.Now().Add(limit)
	for {
		ok, err := done()
		if ok && err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return errors.Join(ctx.Err(), err)
		}
		poll := m.breakoutTimes().poll
		if time.Now().Add(poll).After(end) {
			if err == nil {
				err = errBreakoutPollLimit
			}
			return err
		}
		select {
		case <-ctx.Done():
		case <-time.After(poll):
		}
	}
}

// breakoutWithoutLossless returns the default rows without buffermgrd's.
func breakoutWithoutLossless(defaults vlanChangeDB, lossless breakoutLosslessRows) vlanChangeDB {
	out := maps.Clone(defaults)
	maps.DeleteFunc(out, lossless.row)
	return out
}

// breakoutMissingDefaults returns the rows of want (of a CABLE_LENGTH row the
// fields) that db does not have. buffermgrd's rows do not count.
func breakoutMissingDefaults(db, want vlanChangeDB, lossless breakoutLosslessRows) vlanChangeDB {
	missing := vlanChangeDB{}
	for key, fields := range breakoutWithoutLossless(want, lossless) {
		if !breakoutCableRow(key) {
			if db[key] == nil {
				missing[key] = maps.Clone(fields)
			}
			continue
		}
		for field, value := range fields {
			if _, ok := db[key][field]; ok {
				continue
			}
			if missing[key] == nil {
				missing[key] = map[string]string{}
			}
			missing[key][field] = value
		}
	}
	return missing
}

// breakoutDefaultNames names the default rows for a report; of a CABLE_LENGTH
// row the fields, because the row also has those of other ports.
func breakoutDefaultNames(defaults vlanChangeDB) []string {
	var out []string
	for _, key := range slices.Sorted(maps.Keys(defaults)) {
		if !breakoutCableRow(key) {
			out = append(out, key)
			continue
		}
		for _, field := range slices.Sorted(maps.Keys(defaults[key])) {
			out = append(out, key+" field "+field)
		}
	}
	return out
}

// breakoutPresentDefaults lists the rows of want (of a CABLE_LENGTH row the
// fields) that db holds with other content. Rows buffermgrd writes itself do
// not count.
func breakoutPresentDefaults(db, want vlanChangeDB, lossless breakoutLosslessRows) []string {
	var out []string
	for _, key := range slices.Sorted(maps.Keys(want)) {
		if breakoutCableRow(key) {
			for _, field := range slices.Sorted(maps.Keys(want[key])) {
				if v, ok := db[key][field]; ok && v != want[key][field] {
					out = append(out, key+" field "+field)
				}
			}
			continue
		}
		if db[key] != nil && !reflect.DeepEqual(db[key], want[key]) && !lossless.row(key, db[key]) {
			out = append(out, key)
		}
	}
	return out
}

// breakoutOwnDefaults splits the default rows of ports (scope is
// breakoutDefaultScope) into the ones that go with the ports, which are the
// rows the breakout created, unchanged, and buffermgrd's, and the others,
// which somebody else wrote.
func breakoutOwnDefaults(scope vlanChangeDB, ports []string, created vlanChangeDB, lossless breakoutLosslessRows) (own vlanChangeDB, foreign []string) {
	own = vlanChangeDB{}
	for _, key := range slices.Sorted(maps.Keys(scope)) {
		fields := scope[key]
		if breakoutCableRow(key) {
			for _, field := range slices.Sorted(maps.Keys(fields)) {
				if !slices.Contains(ports, field) {
					continue
				}
				if v, ok := created[key][field]; !ok || v != fields[field] {
					foreign = append(foreign, key+" field "+field)
					continue
				}
				if own[key] == nil {
					own[key] = map[string]string{}
				}
				own[key][field] = fields[field]
			}
			continue
		}
		_, identity, _ := strings.Cut(key, "|")
		port, _, _ := strings.Cut(identity, "|")
		if !slices.Contains(ports, port) {
			continue
		}
		if reflect.DeepEqual(created[key], fields) || lossless.row(key, fields) {
			own[key] = maps.Clone(fields)
			continue
		}
		foreign = append(foreign, key)
	}
	return own, foreign
}

// breakoutReferences lists the rows that refer to one of ports, by its name,
// its short sub-interface name or an alias: a VLAN member, an address, an ACL
// binding and so on. The parent's own rows and the per-port default tables
// are not listed; breakoutOwnDefaults judges those.
func breakoutReferences(db vlanChangeDB, p *breakoutPlatform, ports, aliases []string) []string {
	if len(ports) == 0 {
		return nil
	}
	ref := breakoutDependencyPattern(ports, aliases)
	names := breakoutNames(p)
	var out []string
	for _, key := range slices.Sorted(maps.Keys(db)) {
		table, identity, _ := strings.Cut(key, "|")
		switch {
		case table == "PORT" && names[identity], table == "BREAKOUT_CFG", table == "CABLE_LENGTH":
			continue
		case breakoutDefaultTables[table]:
			if port, _, _ := strings.Cut(identity, "|"); slices.Contains(ports, port) {
				continue
			}
		}
		referred := ref.MatchString(key)
		for field, value := range db[key] {
			referred = referred || ref.MatchString(field) || ref.MatchString(value)
		}
		if referred {
			out = append(out, key)
		}
	}
	return out
}

// breakoutAliases returns the aliases in the PORT rows of rows.
func breakoutAliases(rows ...vlanChangeDB) []string {
	var out []string
	for _, target := range rows {
		for _, name := range breakoutPortNames(target) {
			if alias := target["PORT|"+name]["alias"]; alias != "" && !slices.Contains(out, alias) {
				out = append(out, alias)
			}
		}
	}
	return out
}
