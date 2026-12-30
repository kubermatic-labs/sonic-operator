//go:build integration

// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	swerrors "github.com/kubermatic-labs/sonic-operator/internal/switchlet/errors"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn/txntest"
	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
	"github.com/redis/go-redis/v9"
)

// suiteBackend is a disposable switch for txntest: CONFIG_DB in a real Redis,
// the saved configuration in a file with config_db.json's layout, and one
// directory for the journals.
type suiteBackend struct {
	db    *redis.Client
	dir   string
	saved string
	// loaded: SONiC's marker of a loaded CONFIG_DB is set.
	loaded bool

	mu     sync.Mutex
	limit  int // operations until failure; negative: no limit
	failed bool
}

var errSuiteBackend = errors.New("backend unavailable")

// op runs one backend operation. The operation that reaches the limit takes
// effect and still reports failure, as a lost reply does; later ones do not
// run.
func (b *suiteBackend) op(run func() error) error {
	b.mu.Lock()
	limit := b.limit
	if b.limit >= 0 {
		b.limit = max(b.limit-1, 0)
	}
	failed := b.failed
	b.failed = b.failed || limit == 0
	b.mu.Unlock()
	if limit != 0 {
		return run()
	}
	if !failed {
		_ = run()
	}
	return errSuiteBackend
}

func (b *suiteBackend) DialHook(next redis.DialHook) redis.DialHook { return next }
func (b *suiteBackend) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}
func (b *suiteBackend) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		return b.op(func() error { return next(ctx, cmd) })
	}
}

func (b *suiteBackend) running(ctx context.Context) (vlanChangeDB, error) {
	keys, err := b.db.Keys(ctx, "*").Result()
	if err != nil {
		return nil, err
	}
	out := vlanChangeDB{}
	for _, key := range keys {
		if key == configDBInitialized {
			continue // A string, and never saved.
		}
		if out[key], err = b.db.HGetAll(ctx, key).Result(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// save writes the running configuration as SONiC's config save does.
func (b *suiteBackend) save(ctx context.Context) error {
	db, err := b.running(ctx)
	if err != nil {
		return err
	}
	tables := map[string]vlanChangeDB{}
	for key, fields := range db {
		table, row, _ := strings.Cut(key, "|")
		if tables[table] == nil {
			tables[table] = vlanChangeDB{}
		}
		tables[table][row] = fields
	}
	data, err := json.MarshalIndent(tables, "", "    ")
	if err != nil {
		return err
	}
	return os.WriteFile(b.saved, data, 0o600)
}

// reboot loads the saved configuration into an empty CONFIG_DB.
func (b *suiteBackend) reboot(t *testing.T) {
	t.Helper()
	data, err := os.ReadFile(b.saved)
	if err != nil {
		t.Fatal(err)
	}
	var tables map[string]vlanChangeDB
	if err := json.Unmarshal(data, &tables); err != nil {
		t.Fatal(err)
	}
	db := vlanChangeDB{}
	for table, rows := range tables {
		for row, fields := range rows {
			db[table+"|"+row] = fields
		}
	}
	b.seed(t, db)
}

func (b *suiteBackend) seed(t *testing.T, db vlanChangeDB) {
	t.Helper()
	if err := b.db.FlushDB(t.Context()).Err(); err != nil {
		t.Fatal(err)
	}
	for key, fields := range db {
		if err := b.db.HSet(t.Context(), key, fields).Err(); err != nil {
			t.Fatal(err)
		}
	}
	if b.loaded {
		if err := b.db.Set(t.Context(), configDBInitialized, "1", 0).Err(); err != nil {
			t.Fatal(err)
		}
	}
}

// switchlet returns a switchlet on this switch that shares no memory with others.
func (b *suiteBackend) backend(t *testing.T) *SonicBackend {
	t.Helper()
	opts := *b.db.Options()
	client := redis.NewClient(&opts)
	client.AddHook(b)
	t.Cleanup(func() { _ = client.Close() })
	m := &SonicBackend{networkJournalDir: b.dir, clientPool: map[string]*redis.Client{"CONFIG_DB": client}}
	m.saveConfig = func(ctx context.Context) *swtypes.Status {
		if err := b.op(func() error { return b.save(ctx) }); err != nil {
			return swerrors.NewErrorStatus(swerrors.SERVER_ERROR, err.Error())
		}
		return nil
	}
	m.readSavedPortConfig = func() (data []byte, err error) {
		err = b.op(func() error { data, err = os.ReadFile(b.saved); return err })
		return data, err
	}
	return m
}

// newSuiteSwitch fills in everything that is the same for every table group
// in CONFIG_DB.
func newSuiteSwitch(t *testing.T, db *redis.Client, seed vlanChangeDB) (*suiteBackend, *txntest.Switch) {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".lock"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	b := &suiteBackend{db: db, dir: dir, saved: filepath.Join(t.TempDir(), "config_db.json"), limit: -1}
	b.seed(t, seed)
	if err := b.save(t.Context()); err != nil {
		t.Fatal(err)
	}
	text := func(v any, err error) string {
		if err != nil {
			t.Fatal(err)
		}
		data, err := json.MarshalIndent(v, "", " ")
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	return b, &txntest.Switch{
		Running: func(t *testing.T) string { return text(b.running(t.Context())) },
		Saved: func(t *testing.T) string {
			data, err := os.ReadFile(b.saved)
			return text(string(data), err)
		},
		Reboot: b.reboot,
		FailAfter: func(_ *testing.T, n int) func() bool {
			b.mu.Lock()
			defer b.mu.Unlock()
			b.limit, b.failed = n, false
			return func() bool {
				b.mu.Lock()
				defer b.mu.Unlock()
				b.limit = -1
				return b.failed
			}
		},
	}
}

// The network table group passes the suite with a generation that creates a
// row, changes a field it already owns, and adds a field to a row of another
// writer.
func TestNetworkTransactionGroupSuite(t *testing.T) {
	db := newVLANRedis(t)
	type resource struct{ kind, name, key, field, value string }
	owned := resource{"BGPPeer", "192.0.2.1", "BGP_NEIGHBOR|default|192.0.2.1", "admin_status", "up"}
	changed := owned
	changed.value = "down"
	generation := []resource{
		{"VRF", "VrfNew", "VRF|VrfNew", "NULL", "NULL"},
		changed,
		{"PortChannel", "PortChannel2", "PORTCHANNEL|PortChannel2", "mtu", "9000"},
	}
	ensure := func(ctx context.Context, m *SonicBackend, r resource) error {
		m.planNetwork = func(_ vlanChangeDB, q *swtypes.NetworkRequest) (*networkPlan, error) {
			identity, err := networkIdentity(q)
			return &networkPlan{Identity: identity, Desired: vlanChangeDB{r.key: {r.field: r.value}}}, err
		}
		id := "name"
		if r.kind == "BGPPeer" {
			id = "address"
		}
		spec, err := json.Marshal(map[string]string{id: r.name, "value": r.value})
		if err != nil {
			return err
		}
		if _, st := m.EnsureNetworkResource(ctx, &swtypes.NetworkRequest{Kind: r.kind, OwnerID: "uid-" + r.name, Spec: spec}); st != nil {
			return fmt.Errorf("%s: %s", r.name, st.Message)
		}
		return nil
	}
	txntest.TestGroup(t, func(t *testing.T) *txntest.Switch {
		b, sw := newSuiteSwitch(t, db, vlanChangeDB{
			"PORTCHANNEL|PortChannel2": {"min_links": "1"},
			"FOREIGN|x":                {"a": "1"},
		})
		if err := ensure(t.Context(), b.backend(t), owned); err != nil {
			t.Fatal(err)
		}
		var m *SonicBackend
		sw.Open = func(t *testing.T) txn.Group {
			m = b.backend(t)
			g, err := m.NetworkTransactionGroup()
			if err != nil {
				t.Fatal(err)
			}
			return g
		}
		for _, r := range generation {
			sw.Steps = append(sw.Steps, func(ctx context.Context) error { return ensure(ctx, m, r) })
		}
		sw.Foreign = func(t *testing.T) {
			changes := vlanChangeDB{"FOREIGN|x": {"a": "2"}, "FOREIGN|y": {"b": "1"}, "PORTCHANNEL|PortChannel2": {"min_links": "2"}}
			for key, fields := range changes {
				if err := db.HSet(t.Context(), key, fields).Err(); err != nil {
					t.Fatal(err)
				}
			}
		}
		return sw
	})
}
