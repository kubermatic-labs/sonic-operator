// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn"
	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
	"github.com/redis/go-redis/v9"
	"github.com/vishvananda/netlink"
)

// configDBInitialized is the row SONiC writes once config_db.json is loaded
// into CONFIG_DB, at boot and by `config reload`. Without it CONFIG_DB is
// empty or partly loaded, and a missing PORT row means nothing.
const configDBInitialized = "CONFIG_DB_INITIALIZED"

func validateBreakoutRequest(r swtypes.PortBreakoutRequest) error {
	if _, valid := ethernetNumber(r.Port); !valid {
		return fmt.Errorf("invalid parent port %q: a native name such as Ethernet0 is required", r.Port)
	}
	if len(r.Mode) > 64 || !vlanAuthorityBreakoutMode.MatchString(r.Mode) {
		return fmt.Errorf("invalid breakout mode %q of %s", r.Mode, r.Port)
	}
	if r.ChildAdminState != "up" && r.ChildAdminState != "down" {
		return fmt.Errorf("invalid child admin state %q of %s: up or down is required", r.ChildAdminState, r.Port)
	}
	return nil
}

// breakoutNames returns every port name a mode of the parent can produce.
func breakoutNames(p *breakoutPlatform) map[string]bool {
	names := map[string]bool{}
	for _, children := range p.Modes {
		for name := range children {
			names[name] = true
		}
	}
	return names
}

// breakoutPortOwners refuses a breakout while a claim of the network journal
// covers fields of a PORT row the parent can produce, or its BREAKOUT_CFG
// row. That includes names absent from both modes, which are reserved for the
// parent. breakoutDependencies covers every other row.
func breakoutPortOwners(p *breakoutPlatform, owners map[string]string) error {
	names := breakoutNames(p)
	rows := make([]string, 0, len(names)+1)
	rows = append(rows, "BREAKOUT_CFG|"+p.Port)
	for name := range names {
		rows = append(rows, "PORT|"+name)
	}
	slices.Sort(rows)
	var owned []string
	for _, key := range rows {
		if owner := owners[key]; owner != "" {
			owned = append(owned, key+" (owned by "+owner+")")
		}
	}
	if len(owned) == 0 {
		return nil
	}
	return fmt.Errorf("breakout of %s refused: the operator manages fields of ports it deletes or creates: %s. Remove that configuration in an earlier generation; nothing was changed", p.Port, strings.Join(owned, ", "))
}

// breakoutTarget returns the PORT rows of every name the parent can produce,
// and its BREAKOUT_CFG row.
func breakoutTarget(db vlanChangeDB, p *breakoutPlatform) vlanChangeDB {
	target := vlanChangeDB{}
	for name := range breakoutNames(p) {
		if fields, ok := db["PORT|"+name]; ok {
			target["PORT|"+name] = maps.Clone(fields)
		}
	}
	if fields, ok := db["BREAKOUT_CFG|"+p.Port]; ok {
		target["BREAKOUT_CFG|"+p.Port] = maps.Clone(fields)
	}
	return target
}

func breakoutMode(target vlanChangeDB, p *breakoutPlatform) string {
	return target["BREAKOUT_CFG|"+p.Port]["brkout_mode"]
}

// breakoutForeignLanes returns the PORT rows that are not of the parent but
// use one of its lanes.
func breakoutForeignLanes(db vlanChangeDB, p *breakoutPlatform) []string {
	lanes, _ := breakoutLanes(p.Lanes)
	names := breakoutNames(p)
	var out []string
	for _, key := range slices.Sorted(maps.Keys(db)) {
		name, ok := strings.CutPrefix(key, "PORT|")
		if !ok || names[name] {
			continue
		}
		for lane := range strings.SplitSeq(db[key]["lanes"], ",") {
			if lanes[lane] {
				out = append(out, key)
				break
			}
		}
	}
	return out
}

// breakoutConfigMatches checks that CONFIG_DB holds exactly the layout of
// mode: its ports with their lanes, speed, index and subport, no other port
// of the parent, no other port on its lanes, and the BREAKOUT_CFG row.
func breakoutConfigMatches(db vlanChangeDB, p *breakoutPlatform, mode string) error {
	return breakoutPortsMatch(db, p, mode, "lanes", "speed", "index", "subport")
}

// breakoutLayoutMatches is breakoutConfigMatches without the fields that a
// generation may set on a port, such as its speed. It is for a parent port
// that a generation leaves as it is.
func breakoutLayoutMatches(db vlanChangeDB, p *breakoutPlatform, mode string) error {
	return breakoutPortsMatch(db, p, mode, "lanes")
}

func breakoutPortsMatch(db vlanChangeDB, p *breakoutPlatform, mode string, compared ...string) error {
	expected, ok := p.Modes[mode]
	if !ok {
		return fmt.Errorf("BREAKOUT_CFG|%s has the mode %q, which the platform files do not offer", p.Port, mode)
	}
	meta := db["BREAKOUT_CFG|"+p.Port]
	if len(meta) != 1 || meta["brkout_mode"] != mode {
		return fmt.Errorf("BREAKOUT_CFG|%s is not exactly the mode %s", p.Port, mode)
	}
	for _, name := range slices.Sorted(maps.Keys(breakoutNames(p))) {
		row, want := db["PORT|"+name], expected[name]
		switch {
		case want == nil && row != nil:
			return fmt.Errorf("PORT|%s exists, but is not a port of the mode %s", name, mode)
		case want != nil && len(row) == 0:
			return fmt.Errorf("PORT|%s of the mode %s is missing", name, mode)
		}
		for _, field := range compared {
			if value, present := want[field]; present && row[field] != value {
				return fmt.Errorf("PORT|%s has %s %q, not %q of the mode %s", name, field, row[field], value, mode)
			}
		}
	}
	if foreign := breakoutForeignLanes(db, p); len(foreign) > 0 {
		return fmt.Errorf("%s uses lanes of %s", strings.Join(foreign, ", "), p.Port)
	}
	return nil
}

// breakoutTargets returns the PORT rows and the BREAKOUT_CFG row after the
// change r. They are the rows SONiC creates, with these additions: a port
// whose name exists before and after keeps its admin state, MTU, description
// and DHCP rate limit, and its alias when it is not the one SONiC gave it. A
// new port gets the requested admin state, and the MTU of the old ports when
// they agree. A PORT field the switchlet does not know how to carry over is a
// refusal.
func breakoutTargets(db vlanChangeDB, p *breakoutPlatform, r swtypes.PortBreakoutRequest) (vlanChangeDB, error) {
	current := breakoutMode(db, p)
	mtus := map[string][]string{}
	for _, name := range slices.Sorted(maps.Keys(p.Modes[current])) {
		row := db["PORT|"+name]
		mtus[row["mtu"]] = append(mtus[row["mtu"]], "PORT|"+name)
		for _, field := range slices.Sorted(maps.Keys(row)) {
			switch field {
			case "lanes", "speed", "index", "subport", "fec", "alias", "admin_status", "mtu", "description", "dhcp_rate_limit":
			default:
				return nil, fmt.Errorf("PORT|%s has the field %s, which a breakout cannot carry over; remove it first; nothing was changed", name, field)
			}
		}
	}
	if len(mtus) > 1 {
		var differ []string
		for _, mtu := range slices.Sorted(maps.Keys(mtus)) {
			differ = append(differ, fmt.Sprintf("%s mtu %q", strings.Join(mtus[mtu], ", "), mtu))
		}
		return nil, fmt.Errorf("the ports of %s have different MTUs (%s), so the MTU of the new ports is not known; give them the same MTU first; nothing was changed", p.Port, strings.Join(differ, "; "))
	}
	mtu := ""
	for value := range mtus {
		mtu = value
	}
	after := vlanChangeDB{"BREAKOUT_CFG|" + p.Port: {"brkout_mode": r.Mode}}
	for _, name := range slices.Sorted(maps.Keys(p.Modes[r.Mode])) {
		fields := maps.Clone(p.Modes[r.Mode][name])
		old := db["PORT|"+name]
		for _, key := range []string{"mtu", "description", "dhcp_rate_limit"} {
			if value, ok := old[key]; ok {
				fields[key] = value
			}
		}
		if alias, ok := old["alias"]; ok && alias != p.Modes[current][name]["alias"] {
			fields["alias"] = alias
		}
		if _, ok := fields["mtu"]; !ok && mtu != "" {
			fields["mtu"] = mtu
		}
		fields["admin_status"] = r.ChildAdminState
		if old != nil {
			// Without the field a port is down.
			fields["admin_status"] = old["admin_status"]
			switch fields["admin_status"] {
			case "":
				fields["admin_status"] = "down"
			case "up", "down":
			default:
				return nil, fmt.Errorf("PORT|%s has the invalid admin_status %q; nothing was changed", name, old["admin_status"])
			}
		}
		after["PORT|"+name] = fields
	}
	return after, nil
}

// breakoutDefaultScope returns the per-port default rows of every name the
// platform can produce (CABLE_LENGTH restricted to those fields).
func breakoutDefaultScope(db vlanChangeDB, p *breakoutPlatform) vlanChangeDB {
	names := breakoutNames(p)
	out := vlanChangeDB{}
	for key, fields := range db {
		table, identity, _ := strings.Cut(key, "|")
		switch {
		case breakoutDefaultTables[table]:
			port, _, _ := strings.Cut(identity, "|")
			if names[port] {
				out[key] = maps.Clone(fields)
			}
		case table == "CABLE_LENGTH":
			for f, v := range fields {
				if names[f] {
					if out[key] == nil {
						out[key] = map[string]string{}
					}
					out[key][f] = v
				}
			}
		}
	}
	return out
}

// breakoutLosslessRow reports a row buffermgrd writes itself: a BUFFER_PG
// row whose only field is profile, naming a lossless priority-group profile.
// A row with any other field, or in another table, is not buffermgrd's, even
// if one of its values looks like a lossless profile.
func breakoutLosslessRow(key string, fields map[string]string) bool {
	return strings.HasPrefix(key, "BUFFER_PG|") && len(fields) == 1 && breakoutLossless.MatchString(fields["profile"])
}

// breakoutSavedRows decodes the rows of the saved configuration
// (config_db.json) that a breakout changes. Other tables are not decoded.
// Values are converted to their CONFIG_DB form: a list is the field "name@",
// an empty row is NULL.
func breakoutSavedRows(data []byte) (vlanChangeDB, error) {
	var tables map[string]json.RawMessage
	if json.Unmarshal(data, &tables) != nil || tables == nil {
		return nil, fmt.Errorf("the saved configuration is not valid JSON")
	}
	out := vlanChangeDB{}
	for table, raw := range tables {
		if table != "PORT" && table != "BREAKOUT_CFG" && table != "CABLE_LENGTH" && !breakoutDefaultTables[table] {
			continue
		}
		var rows map[string]map[string]any
		if json.Unmarshal(raw, &rows) != nil {
			return nil, fmt.Errorf("the table %s of the saved configuration is invalid", table)
		}
		for name, row := range rows {
			fields := map[string]string{}
			for field, value := range row {
				switch v := value.(type) {
				case string:
					fields[field] = v
				case []any:
					items := make([]string, 0, len(v))
					for _, item := range v {
						items = append(items, fmt.Sprint(item))
					}
					fields[field+"@"] = strings.Join(items, ",")
				default:
					return nil, fmt.Errorf("%s|%s of the saved configuration has an invalid field %s", table, name, field)
				}
			}
			if len(fields) == 0 {
				fields["NULL"] = "NULL"
			}
			out[table+"|"+name] = fields
		}
	}
	return out, nil
}

// breakoutSavedDiffers lists the rows of the parent (its PORT, BREAKOUT_CFG
// and per-port default rows) that differ between CONFIG_DB and the saved
// configuration. Rows buffermgrd writes itself do not count.
func breakoutSavedDiffers(running, saved vlanChangeDB, p *breakoutPlatform) []string {
	rows := func(db vlanChangeDB) vlanChangeDB {
		out := breakoutTarget(db, p)
		for key, fields := range breakoutDefaultScope(db, p) {
			if !breakoutLosslessRow(key, fields) {
				out[key] = fields
			}
		}
		return out
	}
	return changedKeys(rows(running), rows(saved))
}

// breakoutDB returns the client of a SONiC database. Unlike Connect's, it
// never retries, and every call is bounded.
func (m *SonicBackend) breakoutDB(name string) *redis.Client {
	m.poolMutex.Lock()
	defer m.poolMutex.Unlock()
	if m.clientPool == nil {
		m.clientPool = map[string]*redis.Client{}
	}
	if m.clientPool[name] == nil {
		m.clientPool[name] = redis.NewClient(&redis.Options{Addr: m.redisAddr, DB: getRedisDBIDByName(name), DialTimeout: RedisDefaultTimeout, ReadTimeout: RedisDefaultTimeout, WriteTimeout: RedisDefaultTimeout, PoolTimeout: RedisDefaultTimeout, MaxRetries: -1, ContextTimeoutEnabled: true, DisableIndentity: true})
	}
	return m.clientPool[name]
}

// readBreakoutDB reads all of CONFIG_DB, and its raw form for the
// compare-and-swap of a write. It refuses a CONFIG_DB that SONiC is still
// loading.
func (m *SonicBackend) readBreakoutDB(ctx context.Context) (vlanChangeDB, string, error) {
	read := m.vlanChangeSnapshot
	if m.breakoutSnapshot != nil {
		read = m.breakoutSnapshot
	}
	db, raw, err := read(ctx)
	if err != nil {
		return nil, "", err
	}
	if db[configDBInitialized] == nil {
		return nil, "", fmt.Errorf("%w: CONFIG_DB has no %s, so SONiC has not finished loading it; nothing was written", txn.ErrNotReady, configDBInitialized)
	}
	return db, raw, nil
}

// checkBreakoutRuntime checks that SONiC runs exactly the ports of target:
// APPL_DB, STATE_DB and the kernel have each of them with its lanes, speed,
// admin state and MTU, and no other port of the parent. It says nothing about
// the carrier, the ASIC's forwarding or the cable.
func (m *SonicBackend) checkBreakoutRuntime(ctx context.Context, p *breakoutPlatform, target vlanChangeDB) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if m.verifyBreakoutRuntime != nil {
		return m.verifyBreakoutRuntime(ctx, p, target)
	}
	rdb := m.breakoutDB("APPL_DB")
	keys, err := rdb.Keys(ctx, "PORT_TABLE:*").Result()
	if err != nil {
		return err
	}
	slices.Sort(keys)
	seen := map[string]bool{}
	lanes, _ := breakoutLanes(p.Lanes)
	names := breakoutNames(p)
	for _, key := range keys {
		name := strings.TrimPrefix(key, "PORT_TABLE:")
		fields, err := rdb.HGetAll(ctx, key).Result()
		if err != nil {
			return err
		}
		if want, ok := target["PORT|"+name]; ok {
			for _, field := range []string{"lanes", "speed", "admin_status", "mtu"} {
				if value, ok := want[field]; ok && fields[field] != value {
					return fmt.Errorf("APPL_DB %s has %s %q, not %q", key, field, fields[field], value)
				}
			}
			seen[name] = true
			continue
		}
		if names[name] && breakoutHasPort("APPL_DB", fields) {
			return fmt.Errorf("APPL_DB still has %s", key)
		}
		for lane := range strings.SplitSeq(fields["lanes"], ",") {
			if lanes[lane] {
				return fmt.Errorf("APPL_DB %s uses lanes of %s", key, p.Port)
			}
		}
	}
	state := m.breakoutDB("STATE_DB")
	for _, name := range slices.Sorted(maps.Keys(names)) {
		_, wanted := target["PORT|"+name]
		if wanted && !seen[name] {
			return fmt.Errorf("APPL_DB has no PORT_TABLE:%s", name)
		}
		// portsyncd records every port it has created in STATE_DB.
		fields, err := state.HGetAll(ctx, "PORT_TABLE|"+name).Result()
		if err != nil {
			return err
		}
		if wanted && !breakoutHasPort("STATE_DB", fields) {
			return fmt.Errorf("STATE_DB has no PORT_TABLE|%s with state=ok", name)
		}
		link, err := m.getLinkByName(name)
		if wanted {
			if err != nil || link == nil {
				return fmt.Errorf("the kernel has no %s: %v", name, err)
			}
			continue
		}
		if err == nil {
			return fmt.Errorf("the kernel still has %s", name)
		}
		if notFound := (netlink.LinkNotFoundError{}); !errors.As(err, &notFound) {
			return fmt.Errorf("kernel link %s: %w", name, err)
		}
	}
	return ctx.Err()
}

// breakoutPortOIDs reads the SAI OIDs of ports from COUNTERS_DB
// COUNTERS_PORT_NAME_MAP, as port_util.get_interface_oid_map does. A port
// without an entry is left out; a failed read returns the error.
func (m *SonicBackend) breakoutPortOIDs(ctx context.Context, names []string) (map[string]string, error) {
	if m.breakoutOIDs != nil {
		return m.breakoutOIDs(ctx, names)
	}
	out := map[string]string{}
	if len(names) == 0 {
		return out, nil
	}
	values, err := m.breakoutDB("COUNTERS_DB").HMGet(ctx, "COUNTERS_PORT_NAME_MAP", names...).Result()
	if err != nil {
		return nil, err
	}
	for i, v := range values {
		if s, ok := v.(string); ok && strings.HasPrefix(s, "oid:0x") {
			out[names[i]] = s
		}
	}
	return out, nil
}

// breakoutRequireOIDs returns the OIDs of every port in names, or an error
// naming the ports without one. Without the OID the switchlet cannot check
// that orchagent removed the port from ASIC_DB, nor what orchagent holds on it.
func (m *SonicBackend) breakoutRequireOIDs(ctx context.Context, names []string) (map[string]string, error) {
	oids, err := m.breakoutPortOIDs(ctx, names)
	if err != nil {
		return nil, fmt.Errorf("cannot read the port OIDs from COUNTERS_DB COUNTERS_PORT_NAME_MAP: %w", err)
	}
	var missing []string
	for _, name := range names {
		if oids[name] == "" {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("COUNTERS_DB COUNTERS_PORT_NAME_MAP has no OID for %s, so the switchlet could not check that orchagent removed the port from ASIC_DB", strings.Join(missing, ","))
	}
	return oids, nil
}

// breakoutRuntimeUsers lists what orchagent still holds on the ports before a
// breakout starts: router interfaces and neighbours in APPL_DB, and router
// interfaces, bridge ports and LAG members on the port OIDs in ASIC_DB.
// orchagent does not remove a port that is still referenced, so a breakout
// started meanwhile would wait for the removal, time out and roll back.
func (m *SonicBackend) breakoutRuntimeUsers(ctx context.Context, names []string, oids map[string]string) ([]string, error) {
	if m.breakoutBusy != nil {
		return m.breakoutBusy(ctx, names, oids)
	}
	var users []string
	appl := m.breakoutDB("APPL_DB")
	for _, name := range names {
		patterns := []string{"INTF_TABLE:" + name, "INTF_TABLE:" + name + ":*", "NEIGH_TABLE:" + name + ":*"}
		// Sub-interfaces, by the long and the short parent name.
		for _, parent := range []string{name, breakoutShortName(name)} {
			if parent != "" {
				patterns = append(patterns, "INTF_TABLE:"+parent+".*", "NEIGH_TABLE:"+parent+".*")
			}
		}
		for _, pattern := range patterns {
			keys, err := appl.Keys(ctx, pattern).Result()
			if err != nil {
				return nil, err
			}
			for _, k := range keys {
				users = append(users, "APPL_DB "+k)
			}
		}
	}
	byOID := map[string]string{}
	for name, oid := range oids {
		byOID[oid] = name
	}
	asic := m.breakoutDB("ASIC_DB")
	for _, ref := range []struct{ kind, attr string }{
		{"ROUTER_INTERFACE", "SAI_ROUTER_INTERFACE_ATTR_PORT_ID"},
		{"BRIDGE_PORT", "SAI_BRIDGE_PORT_ATTR_PORT_ID"},
		{"LAG_MEMBER", "SAI_LAG_MEMBER_ATTR_PORT_ID"},
	} {
		keys, err := asic.Keys(ctx, "ASIC_STATE:SAI_OBJECT_TYPE_"+ref.kind+":*").Result()
		if err != nil {
			return nil, err
		}
		for _, k := range keys {
			v, err := asic.HGet(ctx, k, ref.attr).Result()
			if err != nil && !errors.Is(err, redis.Nil) {
				return nil, err
			}
			if name := byOID[v]; name != "" {
				users = append(users, fmt.Sprintf("ASIC_DB %s on %s", strings.ToLower(strings.ReplaceAll(ref.kind, "_", " ")), name))
			}
		}
	}
	slices.Sort(users)
	return slices.Compact(users), nil
}

// breakoutPortsFree returns an error naming what orchagent still holds on the
// ports.
func (m *SonicBackend) breakoutPortsFree(ctx context.Context, names []string, oids map[string]string) error {
	users, err := m.breakoutRuntimeUsers(ctx, names, oids)
	if err != nil {
		return fmt.Errorf("cannot read what orchagent holds on the ports: %w", err)
	}
	if len(users) > 0 {
		return fmt.Errorf("orchagent still holds %s, so it would not remove the ports", strings.Join(users, ", "))
	}
	return nil
}

// breakoutChange is one checked breakout: the rows it starts from, the rows it
// writes, and what the switch must have for it. It is a plain value; nothing
// in it changes the switch.
type breakoutChange struct {
	Request  swtypes.PortBreakoutRequest `json:"request"`
	Platform breakoutPlatform            `json:"platform"`
	// Before and After are the PORT rows and the BREAKOUT_CFG row.
	Before vlanChangeDB `json:"before"`
	After  vlanChangeDB `json:"after"`
	// Defaults are the per-port default rows removed with the old ports and
	// created with the new ones.
	Defaults breakoutDefaults `json:"defaults"`
	// OIDs are the SAI OIDs of the old ports.
	OIDs map[string]string `json:"oids"`
}

// planPortBreakout checks requests against the switch, with db as the whole
// CONFIG_DB, and returns the one change they need. It only reads. It refuses, naming the rows and the manual
// step, unless exactly one parent changes its mode and nothing but SONiC's
// per-port defaults refers to its ports. A refusal because SONiC is not ready
// yet is txn.ErrNotReady. network is the network journal.
func (m *SonicBackend) planPortBreakout(ctx context.Context, db vlanChangeDB, requests []swtypes.PortBreakoutRequest, network *networkJournalState) (*breakoutChange, error) {
	change, err := m.changedBreakout(ctx, db, requests)
	if err != nil {
		return nil, err
	}
	p := &change.Platform
	owners := breakoutOwners(network)
	if err := breakoutPortOwners(p, owners); err != nil {
		return nil, err
	}
	defaults, err := breakoutDependencies(db, p, breakoutMode(db, p), change.Request.Mode, owners)
	if err != nil {
		return nil, fmt.Errorf("%w; nothing was changed", err)
	}
	change.Defaults = *defaults
	if change.After, err = breakoutTargets(db, p, change.Request); err != nil {
		return nil, err
	}
	data, err := m.savedConfigFile()
	if err != nil {
		return nil, savedConfigError(err)
	}
	saved, err := breakoutSavedRows(data)
	if err != nil {
		return nil, err
	}
	// A reboot during the change must bring back the old layout, and the
	// rollback must recognise it.
	if differ := breakoutSavedDiffers(db, saved, p); len(differ) > 0 {
		return nil, fmt.Errorf("breakout of %s refused: %s differ between CONFIG_DB and the saved configuration, so a reboot would not bring back the present ports; save the configuration (config save) or undo the unsaved change first; nothing was changed", p.Port, strings.Join(differ, ", "))
	}
	notReady := func(err error) error {
		return fmt.Errorf("%w: breakout of %s waits: %w; nothing was changed", txn.ErrNotReady, p.Port, err)
	}
	if err := m.checkBreakoutRuntime(ctx, p, change.Before); err != nil {
		return nil, notReady(fmt.Errorf("SONiC does not run the present ports as configured: %w", err))
	}
	old := slices.Sorted(maps.Keys(p.Modes[breakoutMode(db, p)]))
	if change.OIDs, err = m.breakoutRequireOIDs(ctx, old); err != nil {
		return nil, notReady(err)
	}
	if err := m.breakoutPortsFree(ctx, old, change.OIDs); err != nil {
		return nil, notReady(err)
	}
	return change, nil
}

// changedBreakout returns the one request that asks for another mode than the
// present one, with its platform and present rows.
func (m *SonicBackend) changedBreakout(ctx context.Context, db vlanChangeDB, requests []swtypes.PortBreakoutRequest) (*breakoutChange, error) {
	var changes []*breakoutChange
	var changed []string
	seen := map[string]bool{}
	for _, r := range requests {
		if err := validateBreakoutRequest(r); err != nil {
			return nil, err
		}
		if seen[r.Port] {
			return nil, fmt.Errorf("the breakout of %s is requested twice", r.Port)
		}
		seen[r.Port] = true
		p, err := m.breakoutCapability(ctx, r.Port, db)
		if err != nil {
			return nil, fmt.Errorf("breakout of %s refused: %w; nothing was changed", r.Port, err)
		}
		if p.Modes[r.Mode] == nil {
			return nil, fmt.Errorf("breakout of %s refused: the platform does not offer the mode %s, only %s; nothing was changed", r.Port, r.Mode, strings.Join(slices.Sorted(maps.Keys(p.Modes)), ", "))
		}
		matches := breakoutConfigMatches
		if breakoutMode(db, p) == r.Mode {
			matches = breakoutLayoutMatches // This port does not change.
		}
		if err := matches(db, p, breakoutMode(db, p)); err != nil {
			return nil, fmt.Errorf("breakout of %s refused: its present ports are not exactly those of a mode: %w; nothing was changed", r.Port, err)
		}
		if breakoutMode(db, p) != r.Mode {
			changes = append(changes, &breakoutChange{Request: r, Platform: *p, Before: breakoutTarget(db, p)})
			changed = append(changed, r.Port)
		}
	}
	switch len(changes) {
	case 0:
		return nil, fmt.Errorf("every requested port already has its breakout mode; there is nothing to change")
	case 1:
		return changes[0], nil
	}
	return nil, fmt.Errorf("the breakout of %s is requested in one generation, and one generation can change only one parent port; request them one after the other; nothing was changed", strings.Join(changed, ", "))
}

// breakoutCapability resolves and validates the platform capability of port.
func (m *SonicBackend) breakoutCapability(ctx context.Context, port string, db vlanChangeDB) (*breakoutPlatform, error) {
	resolve := m.resolveBreakout
	if resolve == nil {
		resolve = m.nativeBreakoutPlatform
	}
	p, err := resolve(ctx, port, db["DEVICE_METADATA|localhost"])
	if err != nil {
		return nil, err
	}
	if err := validateBreakoutPlatform(p); err != nil {
		return nil, fmt.Errorf("the platform files are not usable for %s: %w", port, err)
	}
	if p.Port != port {
		return nil, fmt.Errorf("the platform files describe %s, not %s", p.Port, port)
	}
	return p, nil
}
