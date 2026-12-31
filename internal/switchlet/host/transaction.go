// SPDX-License-Identifier: Apache-2.0
package host

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn"
)

// Table groups of the switchlet's transaction engine for the host kinds. A
// generation that carries a Management or System entry is applied by the
// engine (snapshot, journal, watchdog, apply, verify, confirm, persist); the
// commit-confirm transaction of Engine.Ensure is not used for it.
const (
	ManagementTableGroup = "management"
	SystemTableGroup     = "system"
)

// ManagementDeadline is the commit-confirm deadline of a generation that
// changes management configuration. It is longer than txn.DefaultDeadline:
// a changed MAC cycles the management link, verification pings each
// gateway, and the manager has to reach the switch again over a new
// connection on the management network it just changed. 120 s is the
// commit-confirm window the host write path has always used by default
// (spec.rollbackSeconds), so a switch that a change cuts off is not
// unreachable for longer than operators already plan for. The engine keeps
// a quarter of it (30 s) for the confirmation; apply and verify get 90 s.
const ManagementDeadline = 120 * time.Second

// SystemDeadline is the commit-confirm deadline of a generation that changes
// system configuration. The default's 45 s for apply and verify are too
// short on a slow switch CPU (#253): the switchlet renders the NTP and SNMP
// templates with sonic-cfggen several times before the first restart (21 to
// 37 s passed on a Dell Z9100), restarts the NTP daemon and the SNMP
// container (17 s there) and then renders them again to read the result
// back and to verify it. 120 s leave 90 s for that and 30 s for the
// confirmation, which verifies once more.
const SystemDeadline = 120 * time.Second

// ErrTransactionRequired refuses a host entry outside the transaction
// engine: without it nothing would roll the change back.
var ErrTransactionRequired = errors.New("management and system configuration in a SwitchConfig generation requires the transaction engine (--switchconfig-transactions)")

type candidateKey struct{}

// restoringKey marks the context of a table group's Restore.
type restoringKey struct{}

// saveOutsideTransaction saves the running configuration, except inside a
// transaction or a table group's Restore: the engine saves a generation only
// after its confirmation, and a restore of the network group, which runs
// after the host groups', decides whether the saved configuration has to be
// written again. Saving earlier would save the unconfirmed generation.
func (n *Native) saveOutsideTransaction(ctx context.Context) error {
	if txn.IsWithin(ctx) || ctx.Value(restoringKey{}) != nil {
		return nil
	}
	return n.Save(ctx)
}

// WithManagementCandidate records in ctx the management configuration that
// the transaction started with ctx applies. The management snapshot keeps it:
// a restore may remove only addresses of the snapshot or of the candidate.
func WithManagementCandidate(ctx context.Context, m Management) context.Context {
	return context.WithValue(ctx, candidateKey{}, m)
}

// managementFiles and systemFiles are the native files the groups' writes
// change. A restore puts each back byte for byte, or removes it when it was
// absent.
var (
	managementFiles = map[string]os.FileMode{"/etc/network/interfaces": 0o644, bootFile: 0o600, macDropIn: 0o644}
	ntpFiles        = map[string]os.FileMode{"/etc/chrony/chrony.conf": 0o644, "/etc/ntpsec/ntp.conf": 0o644, chronyStepFile: 0o644}
	snmpFiles       = map[string]os.FileMode{snmpBootstrapPath: 0o600}
)

var (
	managementTables = []string{"MGMT_INTERFACE"}
	ntpTables        = []string{"NTP", "NTP_SERVER"}
	snmpTables       = []string{"SNMP", "SNMP_COMMUNITY", "SNMP_USER"}
)

// hostRowWritable mirrors the rows a host write may change (the CAS
// allowlist of the SONiC adapter). Restore changes no other row.
func hostRowWritable(table, row string) bool {
	switch table {
	case "NTP":
		return row == "global"
	case "NTP_SERVER", "SNMP_COMMUNITY", "SNMP_USER":
		return true
	case "SNMP":
		return row == "LOCATION" || row == "CONTACT"
	case "MGMT_INTERFACE":
		return strings.HasPrefix(row, "eth0|")
	case syslogTable, dnsTable:
		return true
	case metadataTable:
		return row == "localhost" // only its time zone (HostRow)
	}
	return false
}

// hostTxnSnapshot is the restore point of a host table group. It holds the
// group's writable CONFIG_DB rows and native files, which can contain SNMP
// credentials: the transaction journal directory is private, like the saved
// configuration that holds the same values.
type hostTxnSnapshot struct {
	Version int `json:"version"`
	// Claim is the group's claim in the host record.
	Claim *claim `json:"claim,omitempty"`
	// RolledBack is the record's rolled-back claim (management only).
	RolledBack *claim `json:"rolledBack,omitempty"`
	// Rows are the writable rows of the group's tables.
	Rows Database `json:"rows"`
	// Files maps each native file to its content; nil when it was absent.
	Files map[string]*[]byte `json:"files"`
	// Runtime is the management runtime (addresses, routes, active MAC).
	// A management snapshot always holds it: Snapshot fails without it.
	Runtime *Snapshot `json:"runtime,omitempty"`
	// Candidate is the management configuration the transaction applies.
	Candidate *Management `json:"candidate,omitempty"`
}

const hostTxnSnapshotVersion = 1

// hostGroup is the transaction table group of one host kind.
type hostGroup struct {
	e *Engine
	n *Native
	// management selects the management group; otherwise system.
	management bool
	// services selects the tables of servicesGroup, which embeds this group.
	services bool
}

// TransactionGroups returns the management, system and system-services table groups. Their
// writes never save the configuration: the network table group, which every
// SwitchConfig plan lists first, saves it after confirmation and decides on
// rollback whether the saved configuration has to be written again. Each
// group's Persist saves as well, so that its rows are checked in the saved
// configuration.
func (e *Engine) TransactionGroups() ([]txn.Group, error) {
	n, ok := e.backend.(*Native)
	if !ok || n.WithTransactionLocks == nil {
		return nil, fmt.Errorf("the host backend does not support transactions")
	}
	return []txn.Group{&hostGroup{e: e, n: n, management: true}, &hostGroup{e: e, n: n}, &servicesGroup{hostGroup{e: e, n: n, services: true}}}, nil
}

func (g *hostGroup) Name() string {
	if g.management {
		return ManagementTableGroup
	}
	if g.services {
		return ServicesTableGroup
	}
	return SystemTableGroup
}

// Deadline: see ManagementDeadline and SystemDeadline. The switchlet registers
// its host groups with the same values (hostTransactionGroups).
func (g *hostGroup) Deadline() time.Duration {
	if g.management {
		return ManagementDeadline
	}
	return SystemDeadline
}

func (g *hostGroup) tables() []string {
	if g.management {
		return managementTables
	}
	if g.services {
		return serviceTables
	}
	return append(slices.Clone(ntpTables), snmpTables...)
}

func (g *hostGroup) files() map[string]os.FileMode {
	if g.management {
		return managementFiles
	}
	out := maps.Clone(ntpFiles)
	maps.Copy(out, snmpFiles)
	return out
}

func (g *hostGroup) claimOf(r *record) **claim {
	if g.management {
		return &r.Management
	}
	return &r.System
}

// writableRows returns the writable rows of tables in db.
func writableRows(db Database, tables []string) Database {
	out := Database{}
	for _, table := range tables {
		for row, fields := range db[table] {
			if !hostRowWritable(table, row) {
				continue
			}
			if out[table] == nil {
				out[table] = map[string]map[string]string{}
			}
			out[table][row] = maps.Clone(fields)
		}
	}
	return out
}

func rowsEqual(a, b Database, tables []string) bool {
	return scopedEqual(writableRows(a, tables), writableRows(b, tables), tables...)
}

func fileEqual(a, b *[]byte) bool {
	return (a == nil) == (b == nil) && (a == nil || bytes.Equal(*a, *b))
}

func filesEqual(a, b map[string]*[]byte) bool {
	if len(a) != len(b) {
		return false
	}
	for path, content := range a {
		other, ok := b[path]
		if !ok || !fileEqual(content, other) {
			return false
		}
	}
	return true
}

func (n *Native) readFiles(paths map[string]os.FileMode) (map[string]*[]byte, error) {
	out := map[string]*[]byte{}
	for path := range paths {
		b, err := n.read(path)
		switch {
		case errors.Is(err, os.ErrNotExist):
			out[path] = nil
		case err != nil:
			return nil, fmt.Errorf("read %s: %w", path, err)
		default:
			out[path] = &b
		}
	}
	return out, nil
}

func (n *Native) removeFile(path string) error {
	if n.RemoveFile != nil {
		return n.RemoveFile(path)
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return ErrNative
	}
	return nil
}

// requireRestoreDestinations refuses, with Host, a restore that would put a
// file back in a directory the switchlet cannot write (requireDestinations):
// it checks the directory of each file that differs from want.
func (n *Native) requireRestoreDestinations(want map[string]*[]byte, modes map[string]os.FileMode) error {
	if n.Host == nil {
		return nil
	}
	current, err := n.readFiles(modes)
	if err != nil {
		return err
	}
	var dirs []string
	for path := range modes {
		if !fileEqual(want[path], current[path]) {
			dirs = append(dirs, filepath.Dir(path))
		}
	}
	return n.requireDestinations(dirs...)
}

// restoreFiles puts every file back to its snapshot content. It reports
// which files it changed.
func (n *Native) restoreFiles(want map[string]*[]byte, modes map[string]os.FileMode) ([]string, error) {
	current, err := n.readFiles(modes)
	if err != nil {
		return nil, err
	}
	var changed []string
	for _, path := range slices.Sorted(maps.Keys(modes)) {
		w, c := want[path], current[path]
		if fileEqual(w, c) {
			continue
		}
		changed = append(changed, path)
		if w == nil {
			err = n.removeFile(path)
		} else {
			err = n.write(path, *w, modes[path])
		}
		if err != nil {
			return changed, fmt.Errorf("restore %s: %w", path, err)
		}
	}
	return changed, nil
}

func (g *hostGroup) Snapshot(ctx context.Context) ([]byte, error) {
	var out []byte
	err := g.e.withExclusiveRecord(ctx, g.n.transactionLocks, func(locked context.Context, r *record) error {
		if r.Pending != nil {
			return fmt.Errorf("a management change of the host write path awaits its confirmation or recovery; it must finish before a transaction")
		}
		db, err := g.n.Load(locked)
		if err != nil {
			return fmt.Errorf("read the host tables: %w", err)
		}
		files, err := g.n.readFiles(g.files())
		if err != nil {
			return err
		}
		snap := hostTxnSnapshot{Version: hostTxnSnapshotVersion, Claim: *g.claimOf(r), Rows: writableRows(db, g.tables()), Files: files}
		if g.management {
			snap.RolledBack = r.RolledBack
			// Without the runtime (addresses, routes, rules, active MAC) a
			// restore could put back only the rows and files. A failed read
			// refuses the transaction before anything is written, also when
			// it would succeed moments later in EnsureWithin.
			rt, err := g.n.Snapshot(locked)
			if err != nil {
				return fmt.Errorf("read the management runtime: %w", err)
			}
			snap.Runtime = &rt
			if m, ok := ctx.Value(candidateKey{}).(Management); ok {
				snap.Candidate = &m
			}
		} else if q, ok := SystemCandidate(ctx); ok {
			if err := g.n.refuseStartLimit(locked, q); err != nil {
				return err
			}
		}
		out, err = json.Marshal(snap)
		return err
	})
	return out, err
}

// Persist checks that the saved configuration holds the group's rows as
// they run, and saves the configuration when it does not. The network group,
// which every plan lists first, has saved it already then.
func (g *hostGroup) Persist(ctx context.Context) error {
	if err := g.persistRows(ctx); err != nil || g.management {
		return err
	}
	return g.e.withExclusiveRecord(ctx, g.n.transactionLocks, func(_ context.Context, r *record) error {
		return g.n.settleSystemClaim(r.System)
	})
}

func (g *hostGroup) persistRows(ctx context.Context) error {
	return g.n.transactionLocks(ctx, func(locked context.Context) error {
		held := func() (bool, error) {
			db, err := g.n.Load(locked)
			if err != nil {
				return false, err
			}
			saved, err := g.n.saved()
			if err != nil {
				return false, fmt.Errorf("read the saved configuration: %w", err)
			}
			return rowsEqual(db, saved, g.tables()), nil
		}
		ok, err := held()
		if err != nil || ok {
			return err
		}
		if g.n.Persist == nil {
			return ErrStorage
		}
		if err := g.n.Persist(locked); err != nil {
			return fmt.Errorf("config save: %w", err)
		}
		if ok, err = held(); err == nil && !ok {
			err = fmt.Errorf("the saved configuration does not hold the %s rows of the confirmed generation", g.Name())
		}
		return err
	})
}

// Restore puts the group back to its snapshot: the writable rows of its
// tables, the management runtime, the native files and daemons, and the
// group's claim in the host record. It does not save the configuration (see
// TransactionGroups). It takes only the writer locks: a restore must finish
// even while a network operation that the network group restores afterwards
// is pending.
func (g *hostGroup) Restore(ctx context.Context, data []byte) error {
	var snap hostTxnSnapshot
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(&snap); err != nil || snap.Version != hostTxnSnapshotVersion || snap.Files == nil {
		return fmt.Errorf("invalid %s snapshot", g.Name())
	}
	ctx = context.WithValue(ctx, restoringKey{}, true)
	return g.e.withExclusiveRecord(ctx, g.n.transactionLocks, func(locked context.Context, r *record) error {
		var err error
		if g.management {
			err = g.restoreManagement(locked, &snap)
		} else {
			err = g.restoreSystem(locked, &snap)
		}
		// An owed restart is reported last: the settings are back, which
		// the checks below verify.
		var owed error
		if errors.Is(err, txn.ErrRestartOwed) {
			owed, err = err, nil
		}
		if err != nil {
			return err
		}
		db, err := g.n.Load(locked)
		if err != nil {
			return err
		}
		if !rowsEqual(db, snap.Rows, g.tables()) {
			return fmt.Errorf("%s restore not verified in CONFIG_DB", g.Name())
		}
		files, err := g.n.readFiles(g.files())
		if err != nil {
			return err
		}
		if !filesEqual(files, snap.Files) {
			return fmt.Errorf("%s restore not verified in the native files", g.Name())
		}
		changed := false
		if c := g.claimOf(r); !reflect.DeepEqual(*c, snap.Claim) {
			*c, changed = snap.Claim, true
		}
		if g.management && !reflect.DeepEqual(r.RolledBack, snap.RolledBack) {
			r.RolledBack, changed = snap.RolledBack, true
		}
		if changed {
			g.e.proof = proof{}
			if err := g.e.save(r); err != nil {
				return err
			}
		}
		return owed
	})
}

// restoreRows writes the snapshot's writable rows of tables back.
func (g *hostGroup) restoreRows(ctx context.Context, want Database, tables []string) error {
	db, err := g.n.Load(ctx)
	if err != nil {
		return err
	}
	if rowsEqual(db, want, tables) {
		return nil
	}
	after := cloneDB(db)
	for _, table := range tables {
		for row := range after[table] {
			if hostRowWritable(table, row) {
				delete(after[table], row)
			}
		}
		for row, fields := range want[table] {
			if after[table] == nil {
				after[table] = map[string]map[string]string{}
			}
			after[table][row] = maps.Clone(fields)
		}
	}
	if err := g.n.CAS(ctx, db, after); err != nil {
		return fmt.Errorf("restore the %s rows: %w", g.Name(), err)
	}
	return nil
}

func (g *hostGroup) restoreManagement(ctx context.Context, snap *hostTxnSnapshot) error {
	// Snapshot refuses a transaction whose management runtime it cannot
	// read. A snapshot without it cannot prove the kernel restored: the
	// restore stops with this error instead of reporting it done.
	if snap.Runtime == nil {
		return fmt.Errorf("the management snapshot holds no runtime state; restore the management interface by hand")
	}
	current, err := g.n.Snapshot(ctx)
	if err != nil {
		return fmt.Errorf("read the management runtime: %w", err)
	}
	db, err := g.n.Load(ctx)
	if err != nil {
		return err
	}
	// A file it would put back in a directory the switchlet cannot write stops
	// the restore here, before the CAS and every write, and says which.
	if err := g.n.requireRestoreDestinations(snap.Files, managementFiles); err != nil {
		return fmt.Errorf("restore the management interface: %w", err)
	}
	// The rows are written before the kernel state and the files before the
	// systemd reload, and current holds what the rows and the boot file say,
	// not the kernel's addresses. A restore that stopped in between finds
	// rows and files restored already; the marker makes it start over.
	owed, err := g.n.runtimeMarked(managementRestoreOwed)
	if err != nil {
		return err
	}
	files, err := g.n.readFiles(managementFiles)
	if err != nil {
		return err
	}
	restore := owed || !rowsEqual(db, snap.Rows, managementTables) || !managementEqual(current.Management, snap.Runtime.Management) || current.ActiveMAC != snap.Runtime.ActiveMAC
	if restore {
		// The restore renders and writes the kernel state with the
		// switch's programs. Without one it stops here, before the CAS
		// and every write, and says which.
		if err := g.n.missingPrograms(ctx, "Management", nil); err != nil {
			return fmt.Errorf("restore the management interface: %w", err)
		}
	}
	if !restore && filesEqual(files, snap.Files) {
		return nil
	}
	if !owed {
		if err := g.n.writeRuntime(managementRestoreOwed, struct{}{}); err != nil {
			return fmt.Errorf("record the owed management restore: %w", err)
		}
	}
	if restore {
		candidate := snap.Runtime.Management
		if snap.Candidate != nil {
			candidate = *snap.Candidate
		}
		owned := candidate.MAC != ""
		scope := RecoveryScope{MACOwned: &owned, Before: *snap.Runtime, Candidate: candidate, ObservedActiveMAC: snap.Runtime.ActiveMAC}
		if err := g.n.RestoreManagement(ctx, scope); err != nil {
			return fmt.Errorf("restore the management interface: %w", err)
		}
	}
	changed, err := g.n.restoreFiles(snap.Files, managementFiles)
	if err != nil {
		return err
	}
	if owed || slices.Contains(changed, macDropIn) {
		if _, err := g.n.run(ctx, "systemctl", "daemon-reload"); err != nil {
			return fmt.Errorf("reload systemd after restoring %s: %w", macDropIn, err)
		}
	}
	if err := g.n.removeRuntime(managementRestoreOwed); err != nil {
		return fmt.Errorf("clear the owed management restore: %w", err)
	}
	return nil
}

// managementRestoreOwed marks, in the native runtime state, a management
// restore that has not completed.
const managementRestoreOwed = "management.restore-owed.json"

func (g *hostGroup) restoreSystem(ctx context.Context, snap *hostTxnSnapshot) error {
	// A file it would put back in a directory the switchlet cannot write stops
	// the restore here, before the owed-restart marker, the rows and every
	// file are written.
	if err := g.n.requireRestoreDestinations(snap.Files, g.files()); err != nil {
		return fmt.Errorf("restore the system settings: %w", err)
	}
	// A daemon restart is owed from the moment the rows or files of the
	// daemon are put back until it has run: a retried restore finds them
	// restored already and would skip it. A durable marker records it first.
	// A marker that is left behind only repeats a restart.
	ntpOwed, err := g.n.runtimeMarked(ntpRestartOwed)
	if err != nil {
		return err
	}
	ntpDiffers := false
	if !ntpOwed {
		if ntpDiffers, err = g.differs(ctx, snap, ntpTables, ntpFiles); err != nil {
			return err
		}
	}
	snmpOwed, err := g.n.runtimeMarked(snmpRestartOwed)
	if err != nil {
		return err
	}
	if snmpOwed {
		// A restart owed by an earlier attempt: refuse before the rows
		// and files are written again.
		if err := g.n.snmpRestartPrograms(ctx); err != nil {
			return fmt.Errorf("restore SNMP: %w", err)
		}
	} else {
		differs, err := g.differs(ctx, snap, snmpTables, snmpFiles)
		if err != nil {
			return err
		}
		if differs {
			// Also when the transaction changed only NTP: SNMP rows
			// that changed meanwhile restart snmpd. Every step of that
			// restart must be available before anything is written.
			if err := g.n.snmpRestartPrograms(ctx); err != nil {
				return fmt.Errorf("restore SNMP: %w", err)
			}
			if err := g.n.writeRuntime(snmpRestartOwed, struct{}{}); err != nil {
				return fmt.Errorf("record the owed SNMP restart: %w", err)
			}
			snmpOwed = true
		}
	}
	if ntpDiffers {
		if err := g.n.writeRuntime(ntpRestartOwed, struct{}{}); err != nil {
			return fmt.Errorf("record the owed NTP restart: %w", err)
		}
		ntpOwed = true
	}
	if err := g.restoreRows(ctx, snap.Rows, ntpTables); err != nil {
		return err
	}
	if err := g.restoreRows(ctx, snap.Rows, snmpTables); err != nil {
		return err
	}
	if _, err := g.n.restoreFiles(snap.Files, ntpFiles); err != nil {
		return err
	}
	if _, err := g.n.restoreFiles(snap.Files, snmpFiles); err != nil {
		return err
	}
	// The settings are back. A daemon that does not restart holds up neither
	// the other one nor the other table groups.
	var failed error
	if ntpOwed {
		failed = g.restartOwed(ctx, snap, ntpRestartOwed, g.restartNTP)
	}
	if snmpOwed {
		failed = errors.Join(failed, g.restartOwed(ctx, snap, snmpRestartOwed, g.restartSNMP))
	}
	if failed != nil {
		return fmt.Errorf("%w: %w", txn.ErrRestartOwed, failed)
	}
	return nil
}

// restartOwed runs an owed restart and clears its marker once it succeeded.
func (g *hostGroup) restartOwed(ctx context.Context, snap *hostTxnSnapshot, marker string, restart func(context.Context, *hostTxnSnapshot) error) error {
	if err := restart(ctx, snap); err != nil {
		return err
	}
	if err := g.n.removeRuntime(marker); err != nil {
		return fmt.Errorf("clear the owed restart %s: %w", marker, err)
	}
	return nil
}

// ntpRestartOwed is the marker of an NTP restore, as snmpRestartOwed. An
// switchlet or watchdog that does not know it ignores it.
const ntpRestartOwed = "ntp.restore-restart.json"

// ntpRestartTimeout bounds one restart of the NTP daemon in a restore, whose
// start can render the configuration with sonic-cfggen. With a deadline (a
// watchdog pass has 40 seconds) it takes at most half of the time left, so
// that a start that hangs leaves time to restore the other table groups.
func ntpRestartTimeout(ctx context.Context) time.Duration {
	limit := time.Minute
	if deadline, ok := ctx.Deadline(); ok {
		limit = min(limit, time.Until(deadline)/2)
	}
	return limit
}

// restoredNTPService is the NTP service of the switch, from the installed
// host profile. The profile is not checked against the image, as an apply
// does: a restore must also restart the right daemon after the image changed.
func (g *hostGroup) restoredNTPService(snap *hostTxnSnapshot) string {
	backend := g.n.ntpBackend()
	if backend == "ntpsec" || (backend == "" && snap.Files["/etc/chrony/chrony.conf"] == nil && snap.Files["/etc/ntpsec/ntp.conf"] != nil) {
		return "ntpsec.service"
	}
	return "chrony.service"
}

// restartNTP restarts the NTP daemon on the restored configuration and checks
// that systemd runs it: a restart can also end without an error and without a
// daemon. Restored settings that disable NTP do not need a running daemon.
func (g *hostGroup) restartNTP(ctx context.Context, snap *hostTxnSnapshot) error {
	service := g.restoredNTPService(snap)
	restart, cancel := context.WithTimeout(ctx, ntpRestartTimeout(ctx))
	defer cancel()
	_, err := g.n.run(restart, "systemctl", "restart", service)
	out, stateErr := g.n.run(ctx, "systemctl", "show", "--property=ActiveState", "--value", service)
	state := strings.TrimSpace(string(out))
	switch {
	case stateErr != nil:
		state = "in an unknown state"
		if err == nil {
			err = stateErr
		}
	case err == nil && state == "active":
		return nil
	case snap.Rows["NTP"]["global"]["admin_state"] == "disabled" && (state == "inactive" || state == "failed"):
		return nil
	case !slices.Contains([]string{"active", "reloading", "inactive", "failed", "activating", "deactivating", "maintenance"}, state):
		state = "in an unknown state"
	}
	if err == nil {
		err = ErrNative
	}
	err = g.n.startFailure(ctx, service, err)
	return fmt.Errorf("restart %s after the NTP restore: the service is %s. The restored settings are in place and the restart is repeated until it succeeds; if it does not, find the cause on the switch with `systemctl status %s`: %w", service, state, service, err)
}

// snmpRestartOwed marks, in the native runtime state, an SNMP restore whose
// daemon restart has not completed.
const snmpRestartOwed = "snmp.restore-restart.json"

// differs reports whether the writable rows of tables or the files of paths
// differ from snap.
func (g *hostGroup) differs(ctx context.Context, snap *hostTxnSnapshot, tables []string, paths map[string]os.FileMode) (bool, error) {
	db, err := g.n.Load(ctx)
	if err != nil {
		return false, err
	}
	if !rowsEqual(db, snap.Rows, tables) {
		return true, nil
	}
	files, err := g.n.readFiles(paths)
	if err != nil {
		return false, err
	}
	for path, content := range files {
		if !fileEqual(content, snap.Files[path]) {
			return true, nil
		}
	}
	return false, nil
}

// restartSNMP restarts snmpd on the restored configuration. A stopping
// snmpd persists its loaded USM users, so a daemon with persisted users is
// stopped, scrubbed and started (prepareSNMPActivation); there is no plain
// restart to fall back to, which would bring a rolled-back user back. The
// restart is verified: the daemon persists exactly the users of the restored
// SNMP_USER rows.
func (g *hostGroup) restartSNMP(ctx context.Context, snap *hostTxnSnapshot) error {
	_, command, err := g.n.prepareSNMPActivation(ctx, snmpService)
	if err != nil {
		return fmt.Errorf("prepare the snmp restart after the SNMP restore: %w", err)
	}
	if _, err := g.n.run(ctx, command...); err != nil {
		if command[0] == "systemctl" {
			err = g.n.startFailure(ctx, snmpService, err)
		}
		return fmt.Errorf("restart snmp after the SNMP restore: %w", err)
	}
	want := slices.Sorted(maps.Keys(snap.Rows["SNMP_USER"]))
	ready, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	for {
		evidence, err := g.n.daemonEvidence(ready, "snmp")
		if err == nil && slices.Equal(want, slices.Sorted(slices.Values(evidence.PersistedUsers))) {
			return nil
		}
		select {
		case <-ready.Done():
			return fmt.Errorf("snmp does not run the restored SNMPv3 users after the SNMP restore")
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// refusalExplains reports whether a refusal says itself what the operator has
// to do, without a value of the request.
func refusalExplains(err error) bool {
	return errors.Is(err, ErrProgramsMissing) || errors.Is(err, ErrForeign) || errors.Is(err, ErrServices)
}

// EnsureWithin applies q inside the switchlet's transaction engine. It records
// the claim like Ensure but no pending transaction of its own and saves
// nothing: the engine journals, confirms, persists and, on rollback,
// restores through the table groups. A setting that is already in place is
// only claimed.
//
// Settings that the host record does not hold for q's owner yet are claimed
// only if that changes and removes none of the switch's rows (ErrForeign). From
// then on the owner replaces the whole set.
func (e *Engine) EnsureWithin(ctx context.Context, q Request) (out Result, err error) {
	if !txn.IsWithin(ctx) {
		return out, ErrTransactionRequired
	}
	if ValidateRequest(q) != nil {
		return out, ErrInvalid
	}
	n, ok := e.backend.(*Native)
	if !ok {
		return out, fmt.Errorf("%w: the host backend does not support transactions", ErrNative)
	}
	err = e.withExclusiveRecord(ctx, e.backend.Exclusive, func(locked context.Context, r *record) error {
		c := r.System
		if q.Kind == "Management" {
			c = r.Management
		}
		if !ownerMatches(c, q) {
			return fmt.Errorf("%w: the switch's %s is claimed by another object", ErrConflict, strings.ToLower(q.Kind))
		}
		if r.Pending != nil {
			return fmt.Errorf("%w: a management change of the host write path is pending", ErrConflict)
		}
		unclaimed, er := n.unclaimedTables(c, q)
		if er != nil {
			return er
		}
		write := withFirstClaim(locked, unclaimed)
		claimIt := func() error {
			if q.Kind == "Management" {
				r.Management = requestClaim(q)
				if r.RolledBack != nil && *r.RolledBack == *requestClaim(q) {
					r.RolledBack = nil
				}
			} else {
				if err := n.recordSystemClaim(r.System, q); err != nil {
					return err
				}
				r.System = requestClaim(q)
			}
			return e.save(r)
		}
		current, er := e.backend.Observe(locked, q)
		if er == nil && current.ConfigurationVerified && current.RuntimeVerified && current.GatewayVerified {
			if er = n.claimUnchanged(write, q, unclaimed, claimIt); er != nil {
				return er
			}
			out = current
			out.Owner, out.Recovery = q.Owner, "Idle"
			return nil
		}
		if er = e.backend.Validate(write, q); er != nil {
			if refusalExplains(er) {
				return er
			}
			return fmt.Errorf("%w: the switch refused the %s configuration (host profile, templates or current state)", ErrNative, strings.ToLower(q.Kind))
		}
		if er = claimIt(); er != nil {
			return er
		}
		if q.Kind == "System" {
			if er = e.backend.ApplySystem(write, q); er != nil {
				if errors.Is(er, ErrForeign) {
					return er
				}
				if errors.Is(er, ErrStartLimit) || errors.Is(er, ErrServices) {
					return fmt.Errorf("applying the system configuration failed: %w", er)
				}
				return fmt.Errorf("%w: applying the system configuration failed", ErrNative)
			}
		} else {
			before, er := e.backend.Snapshot(locked)
			if er != nil {
				return fmt.Errorf("%w: the management interface could not be read", ErrNative)
			}
			if er = e.backend.ApplyManagement(write, before, *q.Management); er != nil {
				if errors.Is(er, ErrForeign) {
					return er
				}
				return fmt.Errorf("%w: applying the management configuration failed", ErrNative)
			}
		}
		out, er = e.backend.Observe(locked, q)
		if er != nil {
			return fmt.Errorf("%w: the %s configuration could not be read back", ErrNative, strings.ToLower(q.Kind))
		}
		out.Owner, out.Recovery = q.Owner, "Idle"
		return nil
	})
	return out, err
}
