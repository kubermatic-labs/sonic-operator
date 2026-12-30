//go:build integration

// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/artifactstate"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn"
	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
)

// refused checks that err names every one of want, and that the switch is as
// found.
func (r *breakoutRun) refused(t *testing.T, err error, found string, want ...string) {
	t.Helper()
	for _, s := range want {
		if err == nil || !strings.Contains(err.Error(), s) {
			t.Fatalf("the report does not have %q: %v", s, err)
		}
	}
	if got := r.sw.Running(t); got != found {
		t.Fatalf("written although it was refused:\n%s\nwant\n%s", got, found)
	}
}

// Somebody else writes to a port of the breakout after one of its steps. The
// next step that writes refuses, names the row and says how far the breakout
// got. Without the row, the rollback finishes.
func TestBreakoutApplyStopsAtForeignRows(t *testing.T) {
	db := newVLANRedis(t)
	type row struct {
		key    string
		fields map[string]string
	}
	for _, tc := range []struct {
		after int
		rows  []row
		state string
	}{
		{after: 1, state: "the ports Ethernet0 are shut down, and nothing was deleted", rows: []row{
			{"VLAN_MEMBER|Vlan100|Ethernet0", map[string]string{"tagging_mode": "tagged"}},
			{"INTERFACE|Ethernet0|10.0.0.1/31", map[string]string{"NULL": "NULL"}},
			{"PORT_QOS_MAP|Ethernet0", map[string]string{"tc_to_queue_map": "CUSTOM"}},
			{"BUFFER_PG|Ethernet0|0", map[string]string{"profile": "custom"}},
			{"BUFFER_PG|Ethernet0|6", map[string]string{"profile": "pg_lossless_100000_5m_profile"}},
			{"BUFFER_PG|Ethernet0|3-4", map[string]string{"profile": "pg_lossless_100000_300m_profile"}},
			// The profile of the new speed: buffermgrd cannot have written it yet.
			{"BUFFER_PG|Ethernet0|3-4", map[string]string{"profile": "pg_lossless_25000_5m_profile"}},
			{"PORT_QOS_MAP|Ethernet0", nil},
			{"PORT|Ethernet0", map[string]string{"description": "changed"}},
			{"PORT|Ethernet99", map[string]string{"lanes": "99", "description": "Ethernet0"}},
		}},
		{after: 3, state: "while the ports were removed", rows: []row{
			{"PORT|Ethernet1", map[string]string{"lanes": "50", "speed": "25000"}},
			{"PORT|Ethernet99", map[string]string{"lanes": "51"}},
			{"BREAKOUT_CFG|Ethernet0", map[string]string{"brkout_mode": "2x50G"}},
		}},
		{after: 3, state: "while the old ports were removed", rows: []row{
			{"VLAN_MEMBER|Vlan100|Ethernet1", map[string]string{"tagging_mode": "tagged"}},
			{"PORT_QOS_MAP|Ethernet2", map[string]string{"tc_to_queue_map": "CUSTOM"}},
			{"BUFFER_PG|Ethernet2|6", map[string]string{"profile": "pg_lossless_25000_5m_profile"}},
			{"BUFFER_PG|Ethernet2|3-4", map[string]string{"profile": "pg_lossless_25000_300m_profile"}},
			{"CABLE_LENGTH|AZURE", map[string]string{"Ethernet3": "40m"}},
		}},
	} {
		for _, row := range tc.rows {
			t.Run(fmt.Sprintf("%s %v after step %d", row.key, row.fields, tc.after), func(t *testing.T) {
				r := startBreakout(t, db, breakoutTestDB(), splitEthernet0())
				r.apply(t, tc.after)
				old := db.HGetAll(t.Context(), row.key).Val()
				if row.fields == nil {
					if err := db.Del(t.Context(), row.key).Err(); err != nil {
						t.Fatal(err)
					}
				}
				for field, value := range row.fields {
					r.set(t, row.key, field, value)
				}
				r.orch.tick()
				found := r.sw.Running(t)
				next := map[int]int{1: 1, 3: 3}[tc.after]
				r.refused(t, r.steps[next](txn.Within(t.Context())), found, row.key, tc.state)
				if err := db.Del(t.Context(), row.key).Err(); err != nil {
					t.Fatal(err)
				}
				for field, value := range old {
					r.set(t, row.key, field, value)
				}
				r.orch.tick()
				r.restored(t)
			})
		}
	}
}

// Under an artifact reservation no step of a breakout writes, but the rollback
// of one that wrote before does.
func TestBreakoutUnderArtifactReservation(t *testing.T) {
	db := newVLANRedis(t)
	for _, step := range []int{0, 1, 3} {
		t.Run(fmt.Sprint("step ", step), func(t *testing.T) {
			r := startBreakout(t, db, breakoutTestDB(), splitEthernet0())
			r.apply(t, step)
			if err := artifactstate.Store(r.artifacts, artifactstate.Reservation{Version: 1, Owner: "artifact", Token: strings.Repeat("a", 32), Manifest: strings.Repeat("b", 64), Phase: "Active"}); err != nil {
				t.Fatal(err)
			}
			found := r.sw.Running(t)
			err := r.steps[step](txn.Within(t.Context()))
			r.refused(t, err, found)
			if !errors.Is(err, artifactstate.ErrReserved) {
				t.Fatal(err)
			}
			r.restored(t)
		})
	}
	t.Run("rollback of the new ports", func(t *testing.T) {
		r := startBreakout(t, db, breakoutTestDB(), splitEthernet0())
		r.apply(t, len(r.steps))
		if err := artifactstate.Store(r.artifacts, artifactstate.Reservation{Version: 1, Owner: "artifact", Token: strings.Repeat("a", 32), Manifest: strings.Repeat("b", 64), Phase: "Active"}); err != nil {
			t.Fatal(err)
		}
		r.restored(t)
	})
}

// A port of somebody else on the parent's lanes stops the rollback in every
// layout.
func TestBreakoutRestoreStopsAtForeignLanes(t *testing.T) {
	db := newVLANRedis(t)
	for _, after := range []int{1, 3, 4} {
		t.Run(fmt.Sprint("after step ", after), func(t *testing.T) {
			r := startBreakout(t, db, breakoutTestDB(), splitEthernet0())
			r.apply(t, after)
			r.set(t, "PORT|Ethernet99", "lanes", "51")
			r.orch.tick()
			r.refused(t, r.restore(t), r.sw.Running(t), "PORT|Ethernet99", "Remove it; the rollback is retried")
			db.Del(t.Context(), "PORT|Ethernet99")
			r.orch.tick()
			r.restored(t)
		})
	}
}

// Somebody uses a new port between the two writes of the rollback, after it
// was shut down. The port is not deleted.
func TestBreakoutRestoreChecksAgainBeforeTheDelete(t *testing.T) {
	db := newVLANRedis(t)
	for key, field := range map[string]string{
		"VLAN_MEMBER|Vlan100|Ethernet1": "tagging_mode",
		"PORT|Ethernet1":                "description",
	} {
		t.Run(key, func(t *testing.T) {
			r := startBreakout(t, db, breakoutTestDB(), splitEthernet0())
			r.apply(t, len(r.steps))
			written := false
			r.orch.onTick = func() {
				if !written && db.HGet(t.Context(), "PORT|Ethernet0", "admin_status").Val() == "down" {
					written = true
					r.set(t, key, field, "tagged")
				}
			}
			err := r.restore(t)
			if !written || err == nil || !strings.Contains(err.Error(), key) {
				t.Fatalf("row written %v, rollback: %v", written, err)
			}
			if db.HGet(t.Context(), key, field).Val() != "tagged" || db.Exists(t.Context(), "PORT|Ethernet1").Val() == 0 {
				t.Fatal("the port or the row was deleted")
			}
			db.HDel(t.Context(), key, field)
			r.restored(t)
		})
	}
}

// The rollback is over only when CONFIG_DB has the previous layout and SONiC
// runs it.
func TestBreakoutRestoreFinishes(t *testing.T) {
	db := newVLANRedis(t)
	unfinished := func(t *testing.T, r *breakoutRun, want ...string) {
		t.Helper()
		err := r.soon(func() error { return r.restore(t) })
		r.refused(t, err, r.sw.Running(t), want...)
		if _, err := os.Stat(filepath.Join(r.txn, breakoutProgressFile)); err != nil {
			t.Fatalf("the progress is forgotten: %v", err)
		}
	}
	t.Run("another speed", func(t *testing.T) {
		r := startBreakout(t, db, breakoutTestDB(), splitEthernet0())
		r.apply(t, 1)
		r.set(t, "PORT|Ethernet0", "speed", "40000")
		unfinished(t, r, "PORT|Ethernet0 has speed", "Set it back")
		r.set(t, "PORT|Ethernet0", "speed", "100000")
		r.restored(t)
	})
	t.Run("SONiC does not run the port", func(t *testing.T) {
		r := startBreakout(t, db, breakoutTestDB(), splitEthernet0())
		r.apply(t, 3)
		r.orch.stopped = true
		unfinished(t, r, "put the previous ports Ethernet0 back in CONFIG_DB, and waits", "reboot the switch")
		r.orch.stopped = false
		r.restored(t)
	})
}

// SONiC does not remove the old port, and an administrator adds the PORT row
// back by hand. The rollback adds the default rows the breakout deleted with
// it.
func TestBreakoutRestoreAddsMissingDefaultRows(t *testing.T) {
	db := newVLANRedis(t)
	r := startBreakout(t, db, breakoutTestDB(), splitEthernet0())
	r.apply(t, 3)
	for field, value := range breakoutTestDB()["PORT|Ethernet0"] {
		r.set(t, "PORT|Ethernet0", field, value)
	}
	r.set(t, "BUFFER_PG|Ethernet0|3-4", "profile", "pg_lossless_100000_5m_profile") // buffermgrd
	r.orch.tick()
	r.restored(t)
}

// A port in neither layout has a row in STATE_DB from an earlier breakout.
// The rollback does not wait for a port it never touched.
func TestBreakoutRestoreIgnoresPortOfAnotherMode(t *testing.T) {
	db := newVLANRedis(t)
	s := newBreakoutSwitch(t, db, breakoutTestDB())
	s.platform = func() *breakoutPlatform {
		p := breakoutTestPlatform()
		p.Modes["2x50G"] = vlanChangeDB{
			"Ethernet0": {"lanes": "49,50", "speed": "50000", "alias": "etp1a", "index": "1", "subport": "1"},
			"Ethernet2": {"lanes": "51,52", "speed": "50000", "alias": "etp1b", "index": "1", "subport": "2"},
		}
		return p
	}
	s.orch.must(s.orch.dbs["STATE_DB"].HSet(t.Context(), "PORT_TABLE|Ethernet3", "state", "ok"))
	r := s.start(t, []swtypes.PortBreakoutRequest{{Port: "Ethernet0", Mode: "2x50G", ChildAdminState: "up"}})
	r.apply(t, len(r.steps))
	r.restored(t)
}

// Verify and the rollback do not take a row that only xcvrd wrote for a port
// that SONiC runs.
func TestBreakoutVerifyNeedsPortState(t *testing.T) {
	db := newVLANRedis(t)
	s := newBreakoutSwitch(t, db, breakoutTestDB())
	l := s.switchlet(t)
	ctx := WithPortBreakouts(txn.Within(t.Context()), splitEthernet0())
	if _, err := l.breakout.Snapshot(ctx); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(l.m.ApplyPortBreakout(ctx), l.m.VerifyPortBreakout(ctx)); err != nil {
		t.Fatal(err)
	}
	s.orch.must(s.orch.dbs["STATE_DB"].HDel(ctx, "PORT_TABLE|Ethernet1", "state"))
	s.orch.must(s.orch.dbs["STATE_DB"].HSet(ctx, "PORT_TABLE|Ethernet1", "NPU_SI_SETTINGS_SYNC_STATUS", "NPU_SI_SETTINGS_DEFAULT"))
	if err := s.soon(func() error { return l.m.VerifyPortBreakout(ctx) }); err == nil || !strings.Contains(err.Error(), "STATE_DB has no PORT_TABLE|Ethernet1 with state=ok") {
		t.Fatal(err)
	}
}

// swss restarts after the breakout deleted the port, and another port gets its
// OID, in the same boot. The rollback does not wait for that port.
func TestBreakoutRestoreAfterSwssRestart(t *testing.T) {
	db := newVLANRedis(t)
	for _, discovered := range []bool{false, true} {
		for _, after := range []int{2, 4} {
			t.Run(fmt.Sprint("discovered ", discovered, " after step ", after), func(t *testing.T) {
				r := startBreakout(t, db, breakoutTestDB(), splitEthernet0())
				r.apply(t, after)
				oids := decodePoint(t, r.snapshot).Change.OIDs
				if after == 4 {
					r.orch.removal = -1
					if err := r.soon(func() error { return r.restore(t) }); err == nil {
						t.Fatal("restored although the ports are still there")
					}
					progress, err := breakoutProgressStore{dir: r.txn}.read()
					if err != nil {
						t.Fatal(err)
					}
					oids = progress.OIDs
				}
				r.orch.removal, r.orch.discovered = 3, discovered
				r.orch.oid = 0x1000
				for r.orch.oid+1 < firstOID(t, oids) {
					r.orch.oid++
				}
				r.orch.restart()
				reused := false
				for name, port := range r.orch.ports {
					for _, oid := range oids {
						reused = reused || name != "Ethernet0" && port.oid == oid
					}
				}
				if !reused {
					t.Fatalf("no port has one of the OIDs %v", oids)
				}
				r.restored(t)
			})
		}
	}
}

func firstOID(t *testing.T, oids map[string]string) int {
	t.Helper()
	first := 0
	for _, oid := range oids {
		var n int
		if _, err := fmt.Sscanf(oid, "oid:0x%x", &n); err != nil {
			t.Fatal(err)
		}
		if first == 0 || n < first {
			first = n
		}
	}
	return first
}

// After a reboot into the new ports, OIDs recorded before it are forgotten. A
// port whose OID is not known then is not looked for by its old one, and an
// OID that happens to be the same as before is one of this boot.
func TestBreakoutRestoreForgetsOIDsOfAnotherBoot(t *testing.T) {
	db := newVLANRedis(t)
	r := startBreakout(t, db, breakoutTestDB(), splitEthernet0())
	r.apply(t, len(r.steps))
	if err := r.save(t.Context()); err != nil { // The network group saved; the confirmation failed after it.
		t.Fatal(err)
	}
	r.set(t, "PORT|Ethernet1", "description", "stops the rollback")
	if err := r.restore(t); err == nil || !strings.Contains(err.Error(), "PORT|Ethernet1") {
		t.Fatal(err)
	}
	old := decodePoint(t, r.snapshot).Change.OIDs["Ethernet0"]
	r.sw.Reboot(t)
	r.orch.must(r.orch.dbs["COUNTERS_DB"].HDel(t.Context(), "COUNTERS_PORT_NAME_MAP", "Ethernet1"))
	r.orch.must(r.orch.dbs["COUNTERS_DB"].HSet(t.Context(), "COUNTERS_PORT_NAME_MAP", "Ethernet0", old))
	r.orch.removal = -1
	err := r.soon(func() error { return r.restore(t) })
	if err == nil || !strings.Contains(err.Error(), "restart swss (systemctl restart swss)") || strings.Contains(err.Error(), "reboot the switch") {
		t.Fatalf("the report does not name what helps: %v", err)
	}
	progress, err := breakoutProgressStore{dir: r.txn}.read()
	if err != nil {
		t.Fatal(err)
	}
	if progress.OIDs["Ethernet1"] != "" || progress.OIDs["Ethernet0"] != old || progress.OIDs["Ethernet2"] != r.orch.ports["Ethernet2"].oid {
		t.Fatalf("recorded OIDs: %v", progress.OIDs)
	}
}

// What the report of a wait that never ends names does end it: a reboot, as
// long as the breakout is not saved, and a restart of swss.
func TestBreakoutWayOut(t *testing.T) {
	db := newVLANRedis(t)
	for name, out := range map[string]func(t *testing.T, r *breakoutRun){
		"reboot":       func(t *testing.T, r *breakoutRun) { r.sw.Reboot(t) },
		"swss restart": func(_ *testing.T, r *breakoutRun) { r.orch.restart() },
	} {
		t.Run(name, func(t *testing.T) {
			r := startBreakout(t, db, breakoutTestDB(), splitEthernet0())
			r.apply(t, len(r.steps))
			r.orch.removal = -1
			err := r.soon(func() error { return r.restore(t) })
			for _, want := range []string{"reboot the switch: /etc/sonic/config_db.json has the previous ports", "drops every other change of CONFIG_DB on the switch that is not saved", "do not run config save"} {
				if err == nil || !strings.Contains(err.Error(), want) {
					t.Fatalf("the report does not say %q: %v", want, err)
				}
			}
			r.orch.removal = 3
			out(t, r)
			r.restored(t)
		})
	}
}

// Soon after swss started, portmgrd is not told that a port was deleted. The
// breakout waits for it before the delete; the rollback cannot refuse, and
// repeats the notification.
func TestBreakoutBeforePortmgrdSubscribed(t *testing.T) {
	db := newVLANRedis(t)
	t.Run("apply", func(t *testing.T) {
		r := startBreakout(t, db, breakoutTestDB(), splitEthernet0())
		r.orch.late = 60
		r.apply(t, len(r.steps))
		if r.orch.portmgrd == nil || len(r.orch.missed) > 0 {
			t.Fatalf("portmgrd runs: %v; deleted before: %v", r.orch.portmgrd != nil, r.orch.missed)
		}
		if got := r.orch.running(); !strings.Contains(got, "Ethernet3") {
			t.Fatalf("SONiC runs:\n%s", got)
		}
	})
	t.Run("restore", func(t *testing.T) {
		r := startBreakout(t, db, breakoutTestDB(), splitEthernet0())
		r.apply(t, len(r.steps))
		r.orch.late = 60
		r.restored(t)
		if len(r.orch.missed) != 4 {
			t.Fatalf("portmgrd missed only %v", r.orch.missed)
		}
	})
	// The deletion is repeated only for a port that APPL_DB still has.
	t.Run("only for ports that are left", func(t *testing.T) {
		r := startBreakout(t, db, breakoutTestDB(), splitEthernet0())
		config := r.orch.dbs["CONFIG_DB"]
		r.orch.must(config.ConfigSet(t.Context(), "notify-keyspace-events", "KEA"))
		events := config.PSubscribe(t.Context(), fmt.Sprintf("__keyspace@%d__:PORT|Ethernet*", config.Options().DB))
		defer func() { _ = events.Close() }()
		if _, err := events.Receive(t.Context()); err != nil {
			t.Fatal(err)
		}
		r.orch.stopped = true
		r.orch.must(config.Del(t.Context(), "PORT|Ethernet0"))
		r.orch.must(r.orch.dbs["APPL_DB"].HSet(t.Context(), "PORT_TABLE:Ethernet1", "pre1", "0x2")) // xcvrd
		if err := r.switchlet(t).m.remindBreakoutRemoval(t.Context(), []string{"Ethernet0", "Ethernet1", "Ethernet2"}); err != nil {
			t.Fatal(err)
		}
		r.orch.must(config.HSet(t.Context(), "PORT|Ethernet99", "end", "1"))
		deleted := map[string]int{}
		for port := ""; port != "Ethernet99"; {
			message, err := events.ReceiveMessage(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if _, port, _ = strings.Cut(message.Channel, "|"); message.Payload == "del" {
				deleted[port]++
			}
		}
		if deleted["Ethernet0"] != 2 || len(deleted) != 1 {
			t.Fatalf("deletions by port: %v, want Ethernet0 twice and no other", deleted)
		}
	})
	// A row that somebody added again is not deleted.
	t.Run("port is back", func(t *testing.T) {
		r := startBreakout(t, db, breakoutTestDB(), splitEthernet0())
		before := r.sw.Running(t)
		if err := r.switchlet(t).m.remindBreakoutRemoval(t.Context(), []string{"Ethernet0"}); err != nil {
			t.Fatal(err)
		}
		if after := r.sw.Running(t); after != before {
			t.Fatalf("changed:\n%s\nwas:\n%s", after, before)
		}
	})
}

// Nothing shuts the old port down. The port is not deleted, and the rollback
// only sets it up again.
func TestBreakoutPortsNotShutDown(t *testing.T) {
	db := newVLANRedis(t)
	r := startBreakout(t, db, breakoutTestDB(), splitEthernet0())
	r.timing.stop = 50 * time.Millisecond
	r.orch.late = 1_000_000
	r.apply(t, 1)
	r.refused(t, r.steps[1](txn.Within(t.Context())), r.sw.Running(t), `PORT_TABLE:Ethernet0 has admin_status "up"`, "portmgrd", "nothing was deleted")
	if n := db.Exists(t.Context(), "PORT|Ethernet0").Val(); n != 1 {
		t.Fatal("the port was deleted")
	}
	r.restored(t)
}

// While SONiC starts, a breakout is not planned, and may be tried again.
func TestBreakoutWaitsForTheStartOfSONiC(t *testing.T) {
	db := newVLANRedis(t)
	snapshot := func(t *testing.T, s *breakoutSwitch, requests []swtypes.PortBreakoutRequest) error {
		t.Helper()
		_, err := s.switchlet(t).breakout.Snapshot(WithPortBreakouts(txn.Within(t.Context()), requests))
		return err
	}
	notReady := func(t *testing.T, err error, want string) {
		t.Helper()
		if !errors.Is(err, txn.ErrNotReady) || !strings.Contains(err.Error(), want) {
			t.Fatalf("not refused with %q: %v", want, err)
		}
	}
	t.Run("ports not initialized", func(t *testing.T) {
		s := newBreakoutSwitch(t, db, breakoutTestDB())
		s.orch.must(s.orch.dbs["APPL_DB"].Del(t.Context(), "PORT_TABLE:PortInitDone"))
		notReady(t, snapshot(t, s, splitEthernet0()), "PORT_TABLE:PortInitDone")
		s.orch.must(s.orch.dbs["APPL_DB"].HSet(t.Context(), "PORT_TABLE:PortInitDone", "lanes", "0"))
		if err := snapshot(t, s, splitEthernet0()); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("port not set up", func(t *testing.T) {
		s := newBreakoutSwitch(t, db, breakoutTestDB())
		s.orch.late = 1_000_000 // From here on the admin state of the netdev stays.
		found := s.sw.Running(t)
		s.orch.must(s.orch.dbs["STATE_DB"].HSet(t.Context(), "PORT_TABLE|Ethernet0", "admin_status", "down"))
		notReady(t, snapshot(t, s, splitEthernet0()), "portmgrd has not set Ethernet0 up")
		notReady(t, snapshot(t, s, splitEthernet0()), "config interface startup Ethernet0")
		if got := s.sw.Running(t); got != found {
			t.Fatalf("written although the breakout was not ready:\n%s", got)
		}
		// Up without a link.
		s.orch.must(s.orch.dbs["STATE_DB"].HSet(t.Context(), "PORT_TABLE|Ethernet0", "admin_status", "up", "netdev_oper_status", "down"))
		if err := snapshot(t, s, splitEthernet0()); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("one port up, the others down", func(t *testing.T) {
		config := splitDB()
		config["PORT|Ethernet1"]["admin_status"] = "up"
		s := newBreakoutSwitch(t, db, config)
		if err := snapshot(t, s, mergeEthernet0()); err != nil {
			t.Fatal(err)
		}
	})
	for name, mtu := range map[string]string{"with an MTU": "9000", "without an MTU": ""} {
		t.Run("all ports down "+name, func(t *testing.T) {
			config := splitDB()
			for i := range 4 {
				row := config[fmt.Sprint("PORT|Ethernet", i)]
				if row["admin_status"] == "up" {
					t.Fatal("a port is up")
				}
				if row["mtu"] = mtu; mtu == "" {
					delete(row, "mtu")
				}
			}
			s := newBreakoutSwitch(t, db, config)
			s.orch.late = 1_000_000 // From here on the MTU of the netdev stays.
			s.orch.must(s.orch.dbs["STATE_DB"].HSet(t.Context(), "PORT_TABLE|Ethernet2", "mtu", "1500"))
			notReady(t, snapshot(t, s, mergeEthernet0()), "portmgrd has not configured Ethernet2")
			if err := snapshot(t, s, mergeEthernet0()); strings.Contains(err.Error(), "set mtu in PORT|Ethernet2") != (mtu == "") {
				t.Fatalf("the hint to set the MTU: %v", err)
			}
			s.orch.must(s.orch.dbs["STATE_DB"].HSet(t.Context(), "PORT_TABLE|Ethernet2", "mtu", cmp.Or(mtu, "9100")))
			if err := snapshot(t, s, mergeEthernet0()); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// The progress file is lost after the ports were shut down. The rollback does
// not report that all is well while a port is down that was up.
func TestBreakoutRestoreWithLostProgressReportsPortsDown(t *testing.T) {
	db := newVLANRedis(t)
	path := func(r *breakoutRun) string { return filepath.Join(r.txn, breakoutProgressFile) }
	t.Run("shut down", func(t *testing.T) {
		r := startBreakout(t, db, breakoutTestDB(), splitEthernet0())
		r.apply(t, 1)
		if err := os.Remove(path(r)); err != nil {
			t.Fatal(err)
		}
		r.refused(t, r.restore(t), r.sw.Running(t), path(r)+" is lost", "Set admin_status of PORT|Ethernet0 to up")
		r.set(t, "PORT|Ethernet0", "admin_status", "up")
		r.orch.tick()
		r.restored(t)
	})
	t.Run("of another transaction", func(t *testing.T) {
		r := startBreakout(t, db, breakoutTestDB(), splitEthernet0())
		r.apply(t, 1)
		if err := (breakoutProgressStore{dir: r.txn}).store(breakoutProgress{Version: breakoutProgressVersion, Snapshot: strings.Repeat("0", 32)}); err != nil {
			t.Fatal(err)
		}
		r.refused(t, r.restore(t), r.sw.Running(t), "PORT|Ethernet0 was admin up")
	})
	t.Run("port put back by hand", func(t *testing.T) {
		r := startBreakout(t, db, breakoutTestDB(), splitEthernet0())
		r.apply(t, 3)
		if err := os.Remove(path(r)); err != nil {
			t.Fatal(err)
		}
		for field, value := range breakoutTestDB()["PORT|Ethernet0"] {
			r.set(t, "PORT|Ethernet0", field, value)
		}
		r.orch.tick()
		r.refused(t, r.restore(t), r.sw.Running(t), path(r)+" is lost", "Put CABLE_LENGTH|AZURE field Ethernet0, PORT_QOS_MAP|Ethernet0 back")
		r.set(t, "CABLE_LENGTH|AZURE", "Ethernet0", "5m")
		for _, key := range []string{"PORT_QOS_MAP|Ethernet0", "BUFFER_PG|Ethernet0|3-4"} {
			for field, value := range breakoutTestDB()[key] {
				r.set(t, key, field, value)
			}
		}
		r.restored(t)
	})
	t.Run("one of four ports put back by hand", func(t *testing.T) {
		r := startBreakout(t, db, splitDB(), mergeEthernet0())
		r.apply(t, 3)
		if err := os.Remove(path(r)); err != nil {
			t.Fatal(err)
		}
		for field, value := range splitDB()["PORT|Ethernet0"] {
			r.set(t, "PORT|Ethernet0", field, value)
		}
		r.orch.tick()
		r.refused(t, r.restore(t), r.sw.Running(t), "PORT|Ethernet1, PORT|Ethernet2, PORT|Ethernet3")
	})
	t.Run("nothing written", func(t *testing.T) {
		r := startBreakout(t, db, breakoutTestDB(), splitEthernet0())
		if err := os.Remove(path(r)); err != nil {
			t.Fatal(err)
		}
		r.restored(t)
	})
}

// buffermgrd learns the speed and the cable length of a new port one after the
// other. For a moment its row has the speed the old port of that name had. The
// rollback does not take that for a foreign row.
func TestBreakoutRestoreAcceptsProfileOfTheOldSpeed(t *testing.T) {
	r := startBreakout(t, newVLANRedis(t), breakoutTestDB(), splitEthernet0())
	r.apply(t, len(r.steps))
	r.set(t, "BUFFER_PG|Ethernet0|3-4", "profile", "pg_lossless_100000_5m_profile")
	r.restored(t)
}

// A default row of an old port that the rollback could not put back stops it
// while the new ports are still in place, not only after it deleted them.
func TestBreakoutRestoreStopsBeforeTheDeleteAtForeignOldDefaults(t *testing.T) {
	db := newVLANRedis(t)
	r := startBreakout(t, db, splitDB(), mergeEthernet0())
	r.apply(t, len(r.steps))
	r.set(t, "PORT_QOS_MAP|Ethernet1", "tc_to_queue_map", "CUSTOM")
	r.refused(t, r.restore(t), r.sw.Running(t), "PORT_QOS_MAP|Ethernet1 has other content", "the new ports Ethernet0 are still in place")
	if err := db.Del(t.Context(), "PORT_QOS_MAP|Ethernet1").Err(); err != nil {
		t.Fatal(err)
	}
	r.restored(t)
}

// If the time of the transaction ends first, the report does not claim that
// the whole limit of the wait has passed.
func TestBreakoutReportsHowLongItWaited(t *testing.T) {
	r := startBreakout(t, newVLANRedis(t), breakoutTestDB(), splitEthernet0())
	r.timing.stop, r.timing.removal, r.timing.converge = time.Hour, time.Hour, time.Hour
	r.orch.late = 1_000_000
	r.apply(t, 1)
	ctx, cancel := context.WithTimeout(txn.Within(t.Context()), 200*time.Millisecond)
	defer cancel()
	if err := r.steps[1](ctx); err == nil || !strings.Contains(err.Error(), "has not shut the ports down within ") || strings.Contains(err.Error(), "1h") {
		t.Fatal(err)
	}
	r.orch.late = 0
}
