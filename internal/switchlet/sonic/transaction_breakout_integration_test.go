//go:build integration

// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn/txntest"
	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
	"github.com/redis/go-redis/v9"
	"github.com/vishvananda/netlink"
)

// fakeOrchagent runs the ports of CONFIG_DB as SONiC does: APPL_DB, STATE_DB,
// ASIC_DB, COUNTERS_DB and the kernel follow it. It moves only when the
// switchlet does something, so a test always sees the same order of events.
// It reports an error when a port is added while the old one on its name or
// lanes is still there, which real orchagent does not survive.
type fakeOrchagent struct {
	t   *testing.T
	dbs map[string]*redis.Client

	mu sync.Mutex
	// removal is how many operations of the switchlet the removal of a port
	// takes; negative: it never ends.
	removal int
	// asicLast: at half of that time only the ASIC still has the port.
	asicLast bool
	// noOIDs: ports get no entry in COUNTERS_DB any more.
	noOIDs bool
	uptime float64
	// discovered: ASIC_DB does not have the lanes of the ports, as for the
	// ports syncd finds at its start.
	discovered bool
	// reclaims: buffermgrd deletes its rows of a port that is down, and writes
	// them again when it is up, as on Mellanox and Barefoot.
	reclaims bool
	stopped  bool
	// late is how many operations of the switchlet it takes until portmgrd
	// runs. Until then ports do not follow CONFIG_DB. It does not learn that
	// ports were deleted before (missed).
	late            int
	portmgrd        *redis.PubSub
	missed, deleted map[string]bool
	// starting: SONiC has not initialized its ports.
	starting bool
	// onTick, if set, runs after every operation of the switchlet, before
	// SONiC does something.
	onTick func()
	ports  map[string]*fakePort
	oid    int
	boot   int
}

type fakePort struct {
	oid, lanes string
	leaving    bool
	left       int
}

func newFakeOrchagent(t *testing.T, config *redis.Client) *fakeOrchagent {
	t.Helper()
	o := &fakeOrchagent{t: t, dbs: map[string]*redis.Client{"CONFIG_DB": config}, removal: 3, oid: 0x1000}
	for _, name := range []string{"APPL_DB", "STATE_DB", "ASIC_DB", "COUNTERS_DB"} {
		opts := *config.Options()
		opts.DB = getRedisDBIDByName(name)
		o.dbs[name] = redis.NewClient(&opts)
		t.Cleanup(func() { _ = o.dbs[name].Close() })
	}
	o.reboot()
	return o
}

func (o *fakeOrchagent) must(cmd redis.Cmder) {
	o.t.Helper()
	if err := cmd.Err(); err != nil {
		o.t.Fatal(err)
	}
}

// reboot starts SONiC on the present CONFIG_DB: everything but CONFIG_DB is
// empty, and the ports get other OIDs.
func (o *fakeOrchagent) reboot() {
	o.mu.Lock()
	o.boot++
	o.mu.Unlock()
	o.restart()
}

// restart is a cold start of swss.
func (o *fakeOrchagent) restart() {
	o.mu.Lock()
	for name, db := range o.dbs {
		if name != "CONFIG_DB" {
			o.must(db.FlushDB(context.Background()))
		}
	}
	o.ports, o.stopped = map[string]*fakePort{}, false
	if !o.starting {
		o.must(o.dbs["APPL_DB"].HSet(context.Background(), "PORT_TABLE:PortInitDone", "lanes", "0"))
	}
	late := o.late
	o.late = 0 // portsyncd takes the ports of CONFIG_DB at its start.
	o.mu.Unlock()
	o.tick()
	o.mu.Lock()
	o.late = late
	o.mu.Unlock()
}

func (o *fakeOrchagent) Now() (txn.BootTime, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return txn.BootTime{ID: fmt.Sprint("boot-", o.boot), Seconds: 100 + o.uptime}, nil
}

// notified reports whether portmgrd knows that PORT|name was deleted.
func (o *fakeOrchagent) notified(name string) bool {
	if o.late > 0 {
		return false
	}
	for o.missed[name] && !o.deleted[name] {
		message, err := o.portmgrd.ReceiveTimeout(context.Background(), time.Millisecond)
		if err != nil {
			return false
		}
		if m, ok := message.(*redis.Message); ok && m.Payload == "del" {
			_, port, _ := strings.Cut(m.Channel, "|")
			o.deleted[port] = true
		}
	}
	return true
}

// startPortmgrd subscribes portmgrd to CONFIG_DB, which has the ports config.
func (o *fakeOrchagent) startPortmgrd(config map[string]map[string]string) {
	ctx, db := context.Background(), o.dbs["CONFIG_DB"]
	o.must(db.ConfigSet(ctx, "notify-keyspace-events", "KEA"))
	o.portmgrd = db.PSubscribe(ctx, fmt.Sprintf("__keyspace@%d__:PORT|*", db.Options().DB))
	o.t.Cleanup(func() { _ = o.portmgrd.Close() })
	if _, err := o.portmgrd.Receive(ctx); err != nil {
		o.t.Fatal(err)
	}
	o.missed, o.deleted = map[string]bool{}, map[string]bool{}
	for name := range o.ports {
		if config[name] == nil {
			o.missed[name] = true
		}
	}
}

// tick lets SONiC work for a moment.
func (o *fakeOrchagent) tick() {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.stopped {
		return
	}
	ctx := context.Background()
	keys, err := o.dbs["CONFIG_DB"].Keys(ctx, "PORT|*").Result()
	if err != nil {
		o.t.Fatal(err)
	}
	config := map[string]map[string]string{}
	for _, key := range keys {
		if config[strings.TrimPrefix(key, "PORT|")], err = o.dbs["CONFIG_DB"].HGetAll(ctx, key).Result(); err != nil {
			o.t.Fatal(err)
		}
	}
	if o.late > 0 {
		if o.late--; o.late == 0 {
			o.startPortmgrd(config)
		}
	}
	for name, port := range o.ports {
		if config[name] == nil && !port.leaving && o.notified(name) {
			port.leaving, port.left = true, o.removal
		}
		if !port.leaving {
			continue
		}
		if port.left > 0 {
			port.left--
		}
		if port.left == 0 || o.asicLast && port.left >= 0 && port.left <= o.removal/2 {
			o.must(o.dbs["APPL_DB"].Del(ctx, "PORT_TABLE:"+name))
			o.must(o.dbs["STATE_DB"].Del(ctx, "PORT_TABLE|"+name))
			o.must(o.dbs["COUNTERS_DB"].HDel(ctx, "COUNTERS_PORT_NAME_MAP", name))
		}
		if port.left == 0 {
			o.must(o.dbs["ASIC_DB"].Del(ctx, "ASIC_STATE:SAI_OBJECT_TYPE_PORT:"+port.oid))
			delete(o.ports, name)
			// xcvrd works its queue off only now, and never deletes this.
			o.must(o.dbs["APPL_DB"].HSet(ctx, "PORT_TABLE:"+name, "pre1", "0x2"))
			o.must(o.dbs["STATE_DB"].HSet(ctx, "PORT_TABLE|"+name, "NPU_SI_SETTINGS_SYNC_STATUS", "NPU_SI_SETTINGS_DEFAULT"))
		}
	}
	if o.late > 0 {
		return
	}
	for _, name := range slices.Sorted(maps.Keys(config)) {
		fields := config[name]
		port := o.ports[name]
		if port == nil {
			for other, p := range o.ports {
				if p.leaving && slices.ContainsFunc(strings.Split(p.lanes, ","), func(lane string) bool {
					return slices.Contains(strings.Split(fields["lanes"], ","), lane)
				}) {
					o.t.Errorf("%s was added while %s still had its lanes", name, other)
					return
				}
			}
			o.oid++
			port = &fakePort{oid: fmt.Sprintf("oid:0x%x", o.oid), lanes: fields["lanes"]}
			o.ports[name] = port
			object := []string{"NULL", "NULL"}
			if !o.discovered {
				object = []string{"SAI_PORT_ATTR_HW_LANE_LIST", fmt.Sprintf("%d:%s", len(strings.Split(port.lanes, ",")), port.lanes)}
			}
			o.must(o.dbs["ASIC_DB"].HSet(ctx, "ASIC_STATE:SAI_OBJECT_TYPE_PORT:"+port.oid, object))
			if !o.noOIDs {
				o.must(o.dbs["COUNTERS_DB"].HSet(ctx, "COUNTERS_PORT_NAME_MAP", name, port.oid))
			}
			o.must(o.dbs["STATE_DB"].HSet(ctx, "PORT_TABLE|"+name, "state", "ok"))
		}
		if port.leaving || port.lanes != fields["lanes"] {
			o.t.Errorf("%s was added again before SONiC removed it", name)
			return
		}
		appl := maps.Clone(fields)
		if appl["admin_status"] == "" {
			appl["admin_status"] = "down"
		}
		o.must(o.dbs["APPL_DB"].HSet(ctx, "PORT_TABLE:"+name, appl))
		mtu := fields["mtu"]
		if mtu == "" {
			mtu = portmgrdDefaultMTU
		}
		o.must(o.dbs["STATE_DB"].HSet(ctx, "PORT_TABLE|"+name, "mtu", mtu, "admin_status", appl["admin_status"]))
		if o.reclaims {
			o.buffers(name, fields)
		}
	}
}

// buffers is buffermgrd on Mellanox: a port that is down has no lossless
// priority group.
func (o *fakeOrchagent) buffers(name string, fields map[string]string) {
	ctx, config, key := context.Background(), o.dbs["CONFIG_DB"], "BUFFER_PG|"+name+"|3-4"
	profile := "pg_lossless_" + fields["speed"] + "_" + config.HGet(ctx, "CABLE_LENGTH|AZURE", name).Val() + "_profile"
	if config.Exists(ctx, "PORT_QOS_MAP|"+name).Val() == 0 {
		return
	}
	if fields["admin_status"] == "up" {
		o.must(config.HSet(ctx, key, "profile", profile))
	} else if config.HGet(ctx, key, "profile").Val() == profile {
		o.must(config.Del(ctx, key))
	}
}

// leave sets how much longer the removal of the leaving ports takes.
func (o *fakeOrchagent) leave(ticks int) {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, port := range o.ports {
		if port.leaving {
			port.left = ticks
		}
	}
}

// links is the kernel.
func (o *fakeOrchagent) links(name string) (netlink.Link, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	port := o.ports[name]
	if port == nil || o.asicLast && port.leaving && port.left >= 0 && port.left <= o.removal/2 {
		return nil, netlink.LinkNotFoundError{}
	}
	return &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: name}}, nil
}

func (o *fakeOrchagent) running() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	var out []string
	for name, port := range o.ports {
		out = append(out, name+" lanes "+port.lanes)
	}
	slices.Sort(out)
	return strings.Join(out, "\n")
}

func (o *fakeOrchagent) DialHook(next redis.DialHook) redis.DialHook { return next }
func (o *fakeOrchagent) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}
func (o *fakeOrchagent) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		err := next(ctx, cmd)
		if o.onTick != nil {
			o.onTick()
		}
		o.tick()
		return err
	}
}

// breakoutSwitch is a disposable switch with the ports of breakoutTestDB (or
// another CONFIG_DB), whose saved configuration is the running one.
type breakoutSwitch struct {
	*suiteBackend
	sw   *txntest.Switch
	orch *fakeOrchagent
	txn  string
	// timing are the waits of its backends.
	timing breakoutTiming
	// platform are its platform files.
	platform func() *breakoutPlatform
	// artifacts is its artifact state directory.
	artifacts string
}

func newBreakoutSwitch(t *testing.T, db *redis.Client, config vlanChangeDB) *breakoutSwitch {
	t.Helper()
	config = cloneVLANChangeDB(config)
	delete(config, configDBInitialized)
	s := &breakoutSwitch{txn: t.TempDir(), artifacts: t.TempDir(), platform: breakoutTestPlatform, timing: breakoutTiming{poll: time.Millisecond, stop: 20 * time.Second, removal: 20 * time.Second, remind: 50 * time.Millisecond, converge: 20 * time.Second, oids: 20 * time.Second, pass: 20 * time.Second}}
	if err := errors.Join(os.Chmod(s.txn, 0o700), os.Chmod(s.artifacts, 0o700)); err != nil {
		t.Fatal(err)
	}
	s.suiteBackend, s.sw = newSuiteSwitch(t, db, config)
	s.loaded = true
	s.seed(t, config)
	s.orch = newFakeOrchagent(t, db)
	running := s.sw.Running
	s.sw.Running = func(t *testing.T) string { return running(t) + "\nSONiC runs:\n" + s.orch.running() }
	s.sw.Reboot = func(t *testing.T) { s.reboot(t); s.orch.reboot() }
	return s
}

// soon runs f with short waits, for a wait that does not end. All others have
// 20 s, so that a slow machine does not end them.
func (s *breakoutSwitch) soon(f func() error) error {
	long := s.timing
	defer func() { s.timing = long }()
	s.timing.stop, s.timing.removal, s.timing.converge, s.timing.oids = 100*time.Millisecond, 500*time.Millisecond, 500*time.Millisecond, 100*time.Millisecond
	s.timing.pass = 2 * time.Second
	return f()
}

// breakoutSwitchlet is a switchlet (or a watchdog) on the switch that shares
// no memory with others.
type breakoutSwitchlet struct {
	m        *SonicBackend
	network  txn.Group
	breakout txn.Group
}

func (s *breakoutSwitch) switchlet(t *testing.T) *breakoutSwitchlet {
	t.Helper()
	m := s.backend(t)
	for name, raw := range s.orch.dbs {
		opts := *raw.Options()
		client := redis.NewClient(&opts)
		client.AddHook(s.suiteBackend)
		client.AddHook(s.orch)
		t.Cleanup(func() { _ = client.Close() })
		m.clientPool[name] = client
	}
	m.resolveBreakout = func(context.Context, string, map[string]string) (*breakoutPlatform, error) {
		return s.platform(), nil
	}
	m.artifactStateDir = s.artifacts
	m.linkByName, m.breakoutClock, m.breakoutTiming = s.orch.links, s.orch, &s.timing
	l := &breakoutSwitchlet{m: m}
	var err error
	if l.network, err = m.NetworkTransactionGroup(); err != nil {
		t.Fatal(err)
	}
	if l.breakout, err = m.BreakoutTransactionGroup(s.txn); err != nil {
		t.Fatal(err)
	}
	return l
}

// suiteBreakoutGroup is the breakout group with the requests of the suite's
// generation, and the default deadline, for which the suite's clock waits.
type suiteBreakoutGroup struct {
	txn.Group
	requests []swtypes.PortBreakoutRequest
}

func (g suiteBreakoutGroup) Deadline() time.Duration { return 0 }
func (g suiteBreakoutGroup) Snapshot(ctx context.Context) ([]byte, error) {
	return g.Group.Snapshot(WithPortBreakouts(ctx, g.requests))
}

// reclaimedSplitDB is splitDB on Mellanox with one child up: buffermgrd has
// deleted its rows of the others.
func reclaimedSplitDB() vlanChangeDB {
	db := splitDB()
	db["PORT|Ethernet0"]["admin_status"] = "up"
	for _, name := range []string{"Ethernet1", "Ethernet2", "Ethernet3"} {
		delete(db, "BUFFER_PG|"+name+"|3-4")
	}
	return db
}

func mergeEthernet0() []swtypes.PortBreakoutRequest {
	return []swtypes.PortBreakoutRequest{{Port: "Ethernet0", Mode: breakoutWhole, ChildAdminState: "up"}}
}

// The breakout table group passes the shared crash suite with a split and
// with a merge: after every interruption the old ports, their default rows
// and the ports SONiC runs are back, and the saved configuration is as it was.
func TestBreakoutTransactionGroupSuite(t *testing.T) {
	for _, tc := range []struct {
		name     string
		config   vlanChangeDB
		requests []swtypes.PortBreakoutRequest
		reclaims bool
	}{
		{"split", breakoutTestDB(), splitEthernet0(), false},
		{"merge", splitDB(), mergeEthernet0(), false},
		{"split where buffermgrd reclaims buffers", breakoutTestDB(), splitEthernet0(), true},
		{"merge where buffermgrd reclaims buffers", reclaimedSplitDB(), mergeEthernet0(), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel() // They mostly wait.
			db := newVLANRedis(t)
			txntest.TestGroup(t, func(t *testing.T) *txntest.Switch {
				s := newBreakoutSwitch(t, db, tc.config)
				s.orch.reclaims = tc.reclaims
				// The suite cuts CONFIG_DB off during the rollback, again and
				// again, and each time a wait lasts until its limit.
				s.timing.stop, s.timing.removal, s.timing.converge, s.timing.oids = 2*time.Second, 2*time.Second, 2*time.Second, 2*time.Second
				s.timing.pass = 2 * time.Second
				var l *breakoutSwitchlet
				s.sw.Open = func(t *testing.T) txn.Group {
					l = s.switchlet(t)
					return suiteBreakoutGroup{l.breakout, tc.requests}
				}
				s.sw.Before = func(*testing.T) []txn.Group { return []txn.Group{l.network} }
				for i := range (&SonicBackend{}).breakoutSteps() {
					s.sw.Steps = append(s.sw.Steps, func(ctx context.Context) error { return l.m.breakoutSteps()[i](ctx) })
				}
				s.sw.Steps = append(s.sw.Steps, func(ctx context.Context) error { return l.m.VerifyPortBreakout(ctx) })
				s.sw.Foreign = func(t *testing.T) {
					changes := vlanChangeDB{
						"FOREIGN|x":                     {"a": "2"},
						"PORT|Ethernet4":                {"mtu": "1500"},
						"CABLE_LENGTH|AZURE":            {"Ethernet8": "40m"},
						"VLAN|Vlan100":                  {"vlanid": "100"},
						"VLAN_MEMBER|Vlan100|Ethernet4": {"tagging_mode": "tagged"},
					}
					for key, fields := range changes {
						if err := db.HSet(t.Context(), key, fields).Err(); err != nil {
							t.Fatal(err)
						}
					}
					s.orch.tick()
				}
				return s.sw
			})
		})
	}
}

// breakoutRun is one breakout driven step by step, without the engine.
type breakoutRun struct {
	*breakoutSwitch
	before   string
	saved    string
	snapshot []byte
	steps    []func(context.Context) error
}

func startBreakout(t *testing.T, db *redis.Client, config vlanChangeDB, requests []swtypes.PortBreakoutRequest) *breakoutRun {
	t.Helper()
	return newBreakoutSwitch(t, db, config).start(t, requests)
}

func (s *breakoutSwitch) start(t *testing.T, requests []swtypes.PortBreakoutRequest) *breakoutRun {
	t.Helper()
	r := &breakoutRun{breakoutSwitch: s, before: s.sw.Running(t), saved: s.sw.Saved(t)}
	l := s.switchlet(t)
	var err error
	if r.snapshot, err = l.breakout.Snapshot(WithPortBreakouts(txn.Within(t.Context()), requests)); err != nil {
		t.Fatal(err)
	}
	r.steps = l.m.breakoutSteps()
	return r
}

// apply runs the first n steps.
func (r *breakoutRun) apply(t *testing.T, n int) {
	t.Helper()
	for i, step := range r.steps[:n] {
		if err := step(txn.Within(t.Context())); err != nil {
			t.Fatalf("step %d: %v", i, err)
		}
	}
}

// restore is one rollback attempt of a new process.
func (r *breakoutRun) restore(t *testing.T) error {
	t.Helper()
	return r.switchlet(t).breakout.Restore(txn.Within(t.Context()), r.snapshot)
}

func (r *breakoutRun) restored(t *testing.T) {
	t.Helper()
	if err := r.restore(t); err != nil {
		t.Fatal(err)
	}
	if got := r.sw.Running(t); got != r.before {
		t.Fatalf("not restored:\n%s\nwant\n%s", got, r.before)
	}
	r.notSaved(t)
	if _, err := os.Stat(filepath.Join(r.txn, breakoutProgressFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the progress file is still there: %v", err)
	}
}

func (r *breakoutRun) notSaved(t *testing.T) {
	t.Helper()
	if r.sw.Saved(t) != r.saved {
		t.Fatal("the saved configuration changed")
	}
}

func (r *breakoutRun) set(t *testing.T, key, field, value string) {
	t.Helper()
	if err := r.db.HSet(t.Context(), key, field, value).Err(); err != nil {
		t.Fatal(err)
	}
}

// The saved configuration does not change at any point before the
// confirmation, neither by a step nor by the rollback after it.
func TestBreakoutSavesNothingBeforeConfirmation(t *testing.T) {
	db := newVLANRedis(t)
	for n := range len((&SonicBackend{}).breakoutSteps()) + 1 {
		t.Run(fmt.Sprint("after step ", n), func(t *testing.T) {
			r := startBreakout(t, db, breakoutTestDB(), splitEthernet0())
			r.apply(t, n)
			r.notSaved(t)
			r.restored(t)
		})
	}
}

// Somebody else's row on a port the breakout created, or a change of that
// port, stops the rollback before its first write. The report names the row,
// and the rollback finishes once it is gone.
func TestBreakoutRestoreStopsAtForeignRows(t *testing.T) {
	db := newVLANRedis(t)
	for _, tc := range []struct {
		key, field, value string
		undo              func(ctx context.Context) error
	}{
		{key: "VLAN_MEMBER|Vlan100|Ethernet1", field: "tagging_mode", value: "tagged"},
		{key: "INTERFACE|Ethernet2", field: "NULL", value: "NULL"},
		{key: "VLAN_SUB_INTERFACE|Eth3.10", field: "admin_status", value: "up"},
		{key: "ACL_TABLE|DATA", field: "ports@", value: "Ethernet8,Ethernet3"},
		{key: "SOMETHING_NEW|x", field: "y", value: "etp1b"},
		{key: "BUFFER_PG|Ethernet1|0", field: "profile", value: "custom"},
		{key: "BUFFER_PG|Ethernet0|3-4", field: "profile", value: "custom"},
		{key: "BUFFER_PG|Ethernet1|6", field: "profile", value: "pg_lossless_25000_5m_profile"},
		{key: "BUFFER_PG|Ethernet1|3-4", field: "profile", value: "pg_lossless_25000_300m_profile"},
		{key: "PORT_QOS_MAP|Ethernet1", field: "pfc_enable", value: "3", undo: func(ctx context.Context) error {
			return db.HSet(ctx, "PORT_QOS_MAP|Ethernet1", "pfc_enable", "3,4").Err()
		}},
		{key: "PORT|Ethernet1", field: "description", value: "server 7", undo: func(ctx context.Context) error {
			return db.HDel(ctx, "PORT|Ethernet1", "description").Err()
		}},
		{key: "PORT|Ethernet1", field: "admin_status", value: "up", undo: func(ctx context.Context) error {
			return db.HSet(ctx, "PORT|Ethernet1", "admin_status", "down").Err()
		}},
		{key: "BREAKOUT_CFG|Ethernet0", field: "brkout_mode", value: "2x50G", undo: func(ctx context.Context) error {
			return db.HSet(ctx, "BREAKOUT_CFG|Ethernet0", "brkout_mode", breakoutSplit).Err()
		}},
	} {
		t.Run(tc.key+" "+tc.field, func(t *testing.T) {
			r := startBreakout(t, db, breakoutTestDB(), splitEthernet0())
			r.apply(t, len(r.steps))
			r.set(t, tc.key, tc.field, tc.value)
			r.orch.tick()
			found := r.sw.Running(t)
			err := r.restore(t)
			if err == nil || !strings.Contains(err.Error(), tc.key) || !strings.Contains(err.Error(), "the rollback is retried") {
				t.Fatalf("the rollback does not name %s: %v", tc.key, err)
			}
			if got := r.sw.Running(t); got != found {
				t.Fatalf("the rollback wrote before it stopped:\n%s\nwant\n%s", got, found)
			}
			undo := tc.undo
			if undo == nil {
				undo = func(ctx context.Context) error { return db.Del(ctx, tc.key).Err() }
			}
			if err := undo(t.Context()); err != nil {
				t.Fatal(err)
			}
			r.orch.tick()
			r.restored(t)
		})
	}
}

// Between the delete of the new ports and the add of the old ones, a row that
// would be overwritten stops the rollback too.
func TestBreakoutRestoreKeepsForeignDefaultRow(t *testing.T) {
	db := newVLANRedis(t)
	r := startBreakout(t, db, breakoutTestDB(), splitEthernet0())
	r.apply(t, 3)
	r.set(t, "PORT_QOS_MAP|Ethernet0", "tc_to_queue_map", "CUSTOM")
	err := r.restore(t)
	if err == nil || !strings.Contains(err.Error(), "PORT_QOS_MAP|Ethernet0") || !strings.Contains(err.Error(), "are not back yet") {
		t.Fatal(err)
	}
	if got := db.HGet(t.Context(), "PORT_QOS_MAP|Ethernet0", "tc_to_queue_map").Val(); got != "CUSTOM" {
		t.Fatalf("the foreign row was overwritten with %q", got)
	}
	db.Del(t.Context(), "PORT_QOS_MAP|Ethernet0")
	r.restored(t)
}

// A change of an old port that was only shut down is kept: the rollback gives
// back the admin state and nothing else.
func TestBreakoutRestoreKeepsChangeOfOldPort(t *testing.T) {
	db := newVLANRedis(t)
	r := startBreakout(t, db, breakoutTestDB(), splitEthernet0())
	r.apply(t, 1)
	r.set(t, "PORT|Ethernet0", "description", "changed meanwhile")
	if err := r.restore(t); err != nil {
		t.Fatal(err)
	}
	row := db.HGetAll(t.Context(), "PORT|Ethernet0").Val()
	if row["description"] != "changed meanwhile" || row["admin_status"] != "up" {
		t.Fatalf("PORT|Ethernet0 after the rollback: %v", row)
	}
}

// An old port that somebody set up after the shutdown stays up, although the
// rollback starts others.
func TestBreakoutRestoreKeepsAdminStateOfOldPort(t *testing.T) {
	db := newVLANRedis(t)
	config := splitDB()
	config["PORT|Ethernet0"]["admin_status"] = "up"
	r := startBreakout(t, db, config, mergeEthernet0())
	r.apply(t, 1)
	r.set(t, "PORT|Ethernet1", "admin_status", "up")
	if err := r.restore(t); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"Ethernet0": "up", "Ethernet1": "up", "Ethernet2": "down"} {
		if got := db.HGet(t.Context(), "PORT|"+name, "admin_status").Val(); got != want {
			t.Errorf("%s is %s, want %s", name, got, want)
		}
	}
}

// A change before the first write is found: nothing is written, the generation
// is not judged, and the rollback leaves the change alone.
func TestBreakoutChangedBeforeTheFirstWrite(t *testing.T) {
	db := newVLANRedis(t)
	for _, tc := range []struct {
		key, field, value string
		saved             bool
	}{
		{key: "PORT|Ethernet0", field: "admin_status", value: "down"},
		{key: "PORT_QOS_MAP|Ethernet0", field: "tc_to_queue_map", value: "CUSTOM"},
		{key: "VLAN_MEMBER|Vlan100|Ethernet0", field: "tagging_mode", value: "tagged"},
		{key: "PORT|Ethernet0", field: "speed", value: "40000"},
		// The breakout would still be possible, but not with the planned rows.
		{key: "PORT|Ethernet0", field: "description", value: "changed and saved", saved: true},
	} {
		t.Run(tc.key+" "+tc.field, func(t *testing.T) {
			r := startBreakout(t, db, breakoutTestDB(), splitEthernet0())
			r.set(t, tc.key, tc.field, tc.value)
			if tc.saved {
				if err := r.save(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			r.orch.tick()
			found := r.sw.Running(t)
			err := r.steps[0](txn.Within(t.Context()))
			if !errors.Is(err, txn.ErrNotReady) {
				t.Fatalf("not reported as not ready: %v", err)
			}
			if err := r.restore(t); err != nil {
				t.Fatal(err)
			}
			if got := r.sw.Running(t); got != found {
				t.Fatalf("a change of somebody else was reverted:\n%s\nwant\n%s", got, found)
			}
		})
	}
}

// Somebody else writes between the checks and the first write. The write does
// not happen, and the record that it would is taken back, so that the rollback
// does not revert the change.
func TestBreakoutFirstWriteThatDidNotHappen(t *testing.T) {
	db := newVLANRedis(t)
	r := startBreakout(t, db, breakoutTestDB(), splitEthernet0())
	l := r.switchlet(t)
	if _, err := l.breakout.Snapshot(WithPortBreakouts(txn.Within(t.Context()), splitEthernet0())); err != nil {
		t.Fatal(err)
	}
	// Reads the CONFIG_DB of before the change, so the write must not match.
	stale := true
	l.m.breakoutSnapshot = func(ctx context.Context) (vlanChangeDB, string, error) {
		rows, raw, err := l.m.vlanChangeSnapshot(ctx)
		if stale {
			stale = false
			r.set(t, "PORT|Ethernet0", "admin_status", "down")
			r.orch.tick()
		}
		return rows, raw, err
	}
	l.m.verifyBreakoutRuntime = func(context.Context, *breakoutPlatform, vlanChangeDB) error { return nil }
	if err := l.m.ApplyPortBreakout(txn.Within(t.Context())); !errors.Is(err, txn.ErrNotReady) {
		t.Fatalf("apply: %v", err)
	}
	if progress, err := (breakoutProgressStore{dir: r.txn}).read(); err != nil || progress.Started {
		t.Fatalf("the record of a write that did not happen is still there: %+v %v", progress, err)
	}
	if got := db.HGet(t.Context(), "PORT|Ethernet0", "admin_status").Val(); got != "down" {
		t.Fatalf("admin_status %q", got)
	}
}

// The rollback is killed after it deleted the new ports. SONiC has forgotten
// their names, and only the ASIC still has them. The next attempt knows their
// OIDs from the progress file and waits for them; without the file it would
// add the old port while the ASIC still uses its lanes, which fakeOrchagent
// reports.
func TestBreakoutRestoreResumedWaitsForOIDs(t *testing.T) {
	db := newVLANRedis(t)
	r := startBreakout(t, db, breakoutTestDB(), splitEthernet0())
	r.apply(t, len(r.steps))
	r.orch.removal, r.orch.asicLast = 1_000_000, true
	var oids []string
	for _, name := range []string{"Ethernet0", "Ethernet1", "Ethernet2", "Ethernet3"} {
		oids = append(oids, r.orch.ports[name].oid)
	}
	if err := r.soon(func() error { return r.restore(t) }); err == nil || !strings.Contains(err.Error(), "waits") {
		t.Fatalf("first attempt: %v", err)
	}
	r.orch.leave(r.orch.removal / 2)
	r.orch.tick()
	if n := db.Exists(t.Context(), "PORT|Ethernet0").Val(); n != 0 {
		t.Fatal("the old port is back too early")
	}
	// The second attempt names the OIDs it waits for.
	err := r.soon(func() error { return r.restore(t) })
	for _, oid := range oids {
		if err == nil || !strings.Contains(err.Error(), oid) {
			t.Fatalf("the second attempt does not wait for %s: %v", oid, err)
		}
	}
	r.orch.leave(20)
	r.restored(t)
}

// COUNTERS_DB still has the entry of the old port under the name of the new
// one. The rollback does not take its OID for that of the new port, for which
// it would then not wait.
func TestBreakoutRestoreIgnoresOIDOfTheOldPort(t *testing.T) {
	r := startBreakout(t, newVLANRedis(t), breakoutTestDB(), splitEthernet0())
	r.apply(t, len(r.steps))
	point := decodePoint(t, r.snapshot)
	want := map[string]string{}
	for _, name := range []string{"Ethernet1", "Ethernet2", "Ethernet3"} {
		want[name] = r.orch.ports[name].oid
	}
	r.orch.must(r.orch.dbs["COUNTERS_DB"].HSet(t.Context(), "COUNTERS_PORT_NAME_MAP", "Ethernet0", point.Change.OIDs["Ethernet0"]))
	r.orch.removal = -1
	if err := r.soon(func() error { return r.restore(t) }); err == nil {
		t.Fatal("restored although the ports are still there")
	}
	progress, err := breakoutProgressStore{dir: r.txn}.load(point.ID)
	if err != nil || !maps.Equal(progress.OIDs, want) {
		t.Fatalf("recorded OIDs %v, want %v: %v", progress.OIDs, want, err)
	}
}

// OIDs of another boot say nothing: after a reboot the ASIC may use the same
// number for another port.
func TestBreakoutRestoreIgnoresOIDsOfAnotherBoot(t *testing.T) {
	db := newVLANRedis(t)
	r := startBreakout(t, db, breakoutTestDB(), splitEthernet0())
	r.apply(t, 3)
	oid := decodePoint(t, r.snapshot).Change.OIDs["Ethernet0"]
	r.sw.Reboot(t)
	// Take the state back to where the old port is not in CONFIG_DB.
	for _, key := range []string{"PORT|Ethernet0", "PORT_QOS_MAP|Ethernet0", "BUFFER_PG|Ethernet0|3-4"} {
		db.Del(t.Context(), key)
	}
	db.HDel(t.Context(), "CABLE_LENGTH|AZURE", "Ethernet0")
	r.orch.dbs["ASIC_DB"].HSet(t.Context(), "ASIC_STATE:SAI_OBJECT_TYPE_PORT:"+oid, "NULL", "NULL")
	r.restored(t)
}

func decodePoint(t *testing.T, data []byte) *breakoutRestorePoint {
	t.Helper()
	point, err := decodeBreakoutRestorePoint(data)
	if err != nil {
		t.Fatal(err)
	}
	return point
}

// After a reboot SONiC has the old ports from the saved configuration. The
// rollback writes nothing, and waits while SONiC still loads CONFIG_DB.
func TestBreakoutRestoreAfterReboot(t *testing.T) {
	db := newVLANRedis(t)
	r := startBreakout(t, db, breakoutTestDB(), splitEthernet0())
	r.apply(t, len(r.steps))
	r.sw.Reboot(t)
	db.Del(t.Context(), configDBInitialized)
	db.Del(t.Context(), "PORT|Ethernet0")
	if err := r.restore(t); err == nil || !strings.Contains(err.Error(), configDBInitialized) {
		t.Fatalf("restored into a CONFIG_DB that is still loading: %v", err)
	}
	if n := db.Exists(t.Context(), "PORT|Ethernet0").Val(); n != 0 {
		t.Fatal("the rollback wrote into a CONFIG_DB that is still loading")
	}
	r.sw.Reboot(t)
	r.restored(t)
}

// Without a readable progress file it is not known what was written: the
// rollback stops, writes nothing and names the file. A lost file does not
// pass for a breakout that never started.
func TestBreakoutRestoreWithoutProgressFile(t *testing.T) {
	db := newVLANRedis(t)
	for name, breakFile := range map[string]func(path string) error{
		"invalid": func(path string) error { return os.WriteFile(path, []byte("{"), 0o600) },
		"empty":   func(path string) error { return os.WriteFile(path, nil, 0o600) },
		"version": func(path string) error {
			return os.WriteFile(path, []byte(`{"version":2,"snapshot":"x","started":true}`), 0o600)
		},
		"readable":  func(path string) error { return os.Chmod(path, 0o644) },
		"directory": func(path string) error { return errors.Join(os.Remove(path), os.Mkdir(path, 0o700)) },
		"missing":   os.Remove,
	} {
		t.Run(name, func(t *testing.T) {
			r := startBreakout(t, db, breakoutTestDB(), splitEthernet0())
			r.apply(t, len(r.steps))
			found := r.sw.Running(t)
			path := filepath.Join(r.txn, breakoutProgressFile)
			if err := breakFile(path); err != nil {
				t.Fatal(err)
			}
			if err := r.restore(t); err == nil || !strings.Contains(err.Error(), path) {
				t.Fatalf("the report does not name the file: %v", err)
			}
			if got := r.sw.Running(t); got != found {
				t.Fatalf("written without knowing what to undo:\n%s", got)
			}
		})
	}
}

// orchagent never removes the old port: the apply fails after its limit, and
// the rollback reports what holds it up until orchagent goes on.
func TestBreakoutRemovalThatHangs(t *testing.T) {
	db := newVLANRedis(t)
	r := startBreakout(t, db, breakoutTestDB(), splitEthernet0())
	r.timing.removal = 50 * time.Millisecond
	r.orch.removal = -1
	r.apply(t, 2)
	err := r.steps[2](txn.Within(t.Context()))
	if err == nil || !strings.Contains(err.Error(), "Ethernet0 in ASIC_DB (oid:0x") || !strings.Contains(err.Error(), "Ethernet0 in the kernel") {
		t.Fatalf("wait: %v", err)
	}
	if err := r.soon(func() error { return r.restore(t) }); err == nil || !strings.Contains(err.Error(), "the previous ports Ethernet0 can be added back only then") {
		t.Fatalf("restore: %v", err)
	}
	r.orch.leave(1)
	r.restored(t)
}

// The confirmed breakout is saved, the network records keep a current
// fingerprint, and the configuration without the breakout is a failure.
func TestBreakoutPersist(t *testing.T) {
	db := newVLANRedis(t)
	s := newBreakoutSwitch(t, db, breakoutTestDB())
	l := s.switchlet(t)
	journal, err := l.m.lockNetworkJournal(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	config, _, err := l.m.vlanChangeSnapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	record := func(name, fingerprint string) *networkRecord {
		return &networkRecord{Kind: "Port", OwnerID: "uid", Fingerprint: fingerprint, Fields: vlanChangeDB{"PORT|" + name: {"mtu": "9100"}}, Owned: vlanChangeDB{}}
	}
	state, err := loadNetworkJournal(journal)
	if err != nil {
		t.Fatal(err)
	}
	drifted := vlanChangeHash([]byte("another CONFIG_DB"))
	state.Records = map[string]*networkRecord{"Port|Ethernet4": record("Ethernet4", vlanAuthorityHash(config)), "Port|Ethernet8": record("Ethernet8", drifted)}
	if err := storeNetworkJournal(journal, state); err != nil {
		t.Fatal(err)
	}
	journal.close()

	ctx := WithPortBreakouts(txn.Within(t.Context()), splitEthernet0())
	if _, err := l.breakout.Snapshot(ctx); err != nil {
		t.Fatal(err)
	}
	if err := l.m.ApplyPortBreakout(ctx); err != nil {
		t.Fatal(err)
	}
	if err := l.breakout.Persist(ctx); err == nil || !strings.Contains(err.Error(), "the saved configuration does not have the breakout of Ethernet0") {
		t.Fatalf("a breakout that was not saved passes: %v", err)
	}
	if err := s.save(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := l.breakout.Persist(ctx); err != nil {
		t.Fatal(err)
	}
	if journal, err = l.m.lockNetworkJournal(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer journal.close()
	if state, err = loadNetworkJournal(journal); err != nil {
		t.Fatal(err)
	}
	if config, _, err = l.m.vlanChangeSnapshot(t.Context()); err != nil {
		t.Fatal(err)
	}
	got := []string{state.Records["Port|Ethernet4"].Fingerprint, state.Records["Port|Ethernet8"].Fingerprint}
	if want := []string{vlanAuthorityHash(config), drifted}; !reflect.DeepEqual(got, want) {
		t.Fatalf("fingerprints %v, want %v", got, want)
	}
}

// Outside a transaction, and without a breakout in the generation, nothing is
// written.
func TestBreakoutNeedsATransaction(t *testing.T) {
	db := newVLANRedis(t)
	s := newBreakoutSwitch(t, db, breakoutTestDB())
	l := s.switchlet(t)
	if _, err := l.breakout.Snapshot(txn.Within(t.Context())); err == nil {
		t.Error("a snapshot without a requested breakout")
	}
	snapshot, err := l.breakout.Snapshot(WithPortBreakouts(txn.Within(t.Context()), splitEthernet0()))
	if err != nil {
		t.Fatal(err)
	}
	if err := l.m.ApplyPortBreakout(t.Context()); err == nil {
		t.Error("applied outside a transaction")
	}
	if err := l.breakout.Restore(txn.Within(t.Context()), snapshot); err != nil {
		t.Fatal(err)
	}
	if err := l.m.ApplyPortBreakout(txn.Within(t.Context())); err == nil {
		t.Error("applied after the rollback")
	}
}

// unconfirmedBreakout is a split that was applied and verified and passed its
// deadline without a confirmation. Its switchlet is gone.
func unconfirmedBreakout(t *testing.T, db *redis.Client, before func(i int, orch *fakeOrchagent)) *breakoutRun {
	t.Helper()
	s := newBreakoutSwitch(t, db, breakoutTestDB())
	r := &breakoutRun{breakoutSwitch: s, before: s.sw.Running(t), saved: s.sw.Saved(t)}
	l := s.switchlet(t)
	e := r.engine(t, l, nil)
	if err := e.Recover(t.Context()); err != nil {
		t.Fatal(err)
	}
	plan := breakoutPlan(l, func(i int) { before(i, s.orch) })
	report, err := e.Apply(WithPortBreakouts(t.Context(), splitEthernet0()), plan, "a")
	if err != nil || report.Outcome != txn.OutcomeAwaitingConfirmation {
		t.Fatalf("%+v %v", report, err)
	}
	s.orch.uptime += (breakoutDeadline + txn.WatchdogGrace).Seconds()
	return r
}

func breakoutPlan(l *breakoutSwitchlet, before func(i int)) txn.Plan {
	return txn.Plan{
		Generation: txn.Generation{UID: "sc", Number: 1, Digest: strings.Repeat("0", 64)},
		Groups:     []string{NetworkTableGroup, BreakoutTableGroup},
		Apply: func(ctx context.Context) error {
			for i, step := range l.m.breakoutSteps() {
				before(i)
				if err := step(ctx); err != nil {
					return err
				}
			}
			return nil
		},
		Verify: l.m.VerifyPortBreakout,
	}
}

func (r *breakoutRun) engine(t *testing.T, l *breakoutSwitchlet, watchdog txn.Watchdog) *txn.Engine {
	t.Helper()
	e, err := txn.Open(r.txn, []txn.Group{l.network, l.breakout}, txn.Options{Clock: r.orch, ConfirmSettle: -1, Watchdog: watchdog, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

// watch is one run of the watchdog's process, which has limit until it is
// stopped. It must end by itself before that.
func (r *breakoutRun) watch(t *testing.T, limit time.Duration) (bool, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), limit)
	defer cancel()
	done, err := r.engine(t, r.switchlet(t), nil).Watch(ctx)
	if ctx.Err() != nil {
		t.Fatalf("the pass was cut off after %s: %v", limit, err)
	}
	return done, err
}

func (r *breakoutRun) rolledBack(t *testing.T) {
	t.Helper()
	if got := r.sw.Running(t); got != r.before {
		t.Fatalf("not restored:\n%s\nwant\n%s", got, r.before)
	}
	r.notSaved(t)
	hb, err := txn.ReadHeartbeat(r.txn)
	if err != nil || !slices.Contains(hb.Groups, BreakoutTableGroup) {
		t.Fatalf("heartbeat after the rollback: %+v %v", hb, err)
	}
}

// SONiC takes longer to remove the ports than a pass of the watchdog may
// last. Every pass ends in time and says what it waits for, and one after
// them finishes the rollback. The switchlet does not run.
func TestBreakoutWatchdogNeedsSeveralPasses(t *testing.T) {
	r := unconfirmedBreakout(t, newVLANRedis(t), func(int, *fakeOrchagent) {})
	r.timing.pass, r.timing.margin, r.timing.removal = time.Minute, 300*time.Millisecond, time.Minute
	r.orch.removal = -1
	for pass := range 4 {
		done, err := r.watch(t, time.Second)
		if done || err == nil || !strings.Contains(err.Error(), "SONiC has not removed these ports") || !strings.Contains(err.Error(), "Ethernet3 in ASIC_DB") {
			t.Fatalf("pass %d: %v %v", pass, done, err)
		}
		if _, err := txn.ReadHeartbeat(r.txn); err == nil {
			t.Fatal("a heartbeat although the rollback is incomplete")
		}
		if n := r.db.Exists(t.Context(), "PORT|Ethernet0").Val(); n != 0 {
			t.Fatal("the old port is back too early")
		}
	}
	r.orch.leave(20)
	if done, err := r.watch(t, 10*time.Second); !done || err != nil {
		t.Fatal(done, err)
	}
	r.rolledBack(t)
}

// The new ports never get an OID, for which the rollback waits a little. The
// wait must not use up a pass: then every pass would end before the first
// write.
func TestBreakoutWatchdogWithoutOIDs(t *testing.T) {
	r := unconfirmedBreakout(t, newVLANRedis(t), func(i int, orch *fakeOrchagent) { orch.noOIDs = i == 3 })
	r.timing.pass, r.timing.margin, r.timing.oids = time.Minute, 300*time.Millisecond, time.Minute
	for range 5 {
		done, err := r.watch(t, 1300*time.Millisecond)
		if done {
			r.rolledBack(t)
			return
		}
		t.Log(err)
	}
	t.Fatal("the rollback does not get on")
}

// With less time left than a write may need, a pass changes nothing.
func TestBreakoutRestoreWithoutTime(t *testing.T) {
	r := startBreakout(t, newVLANRedis(t), breakoutTestDB(), splitEthernet0())
	r.apply(t, len(r.steps))
	found := r.sw.Running(t)
	r.timing.margin = time.Minute
	ctx, cancel := context.WithTimeout(txn.Within(t.Context()), 30*time.Second)
	defer cancel()
	if err := r.switchlet(t).breakout.Restore(ctx, r.snapshot); err == nil || !strings.Contains(err.Error(), "goes on in the next one") {
		t.Fatal(err)
	}
	if got := r.sw.Running(t); got != found {
		t.Fatalf("written although the time was up:\n%s", got)
	}
	r.timing.margin = 0
	r.restored(t)
}

// A watchdog of an earlier release does not know the group. The generation is
// refused before anything is written, and the message says what to do.
func TestBreakoutRefusedWithAnOldWatchdog(t *testing.T) {
	s := newBreakoutSwitch(t, newVLANRedis(t), breakoutTestDB())
	r := &breakoutRun{breakoutSwitch: s, before: s.sw.Running(t), saved: s.sw.Saved(t)}
	l := s.switchlet(t)
	old, err := txn.Open(s.txn, []txn.Group{l.network}, txn.Options{Clock: s.orch, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := old.Watch(t.Context()); err != nil {
		t.Fatal(err)
	}
	e := r.engine(t, l, &txn.HeartbeatWatchdog{Dir: s.txn, Groups: []string{NetworkTableGroup}, Clock: s.orch})
	if err := e.Recover(t.Context()); err != nil {
		t.Fatal(err)
	}
	_, err = e.Apply(WithPortBreakouts(t.Context(), splitEthernet0()), breakoutPlan(l, func(int) {}), "a")
	const want = `arm rollback watchdog: the rollback watchdog cannot restore table group "breakout"; upgrade it`
	if err == nil || err.Error() != want {
		t.Fatalf("refusal %q, want %q", err, want)
	}
	if got := s.sw.Running(t); got != r.before {
		t.Fatalf("written:\n%s", got)
	}
	r.notSaved(t)
	if err := e.Guard(t.Context()); err != nil {
		t.Fatalf("the refused generation blocks others: %v", err)
	}
}
