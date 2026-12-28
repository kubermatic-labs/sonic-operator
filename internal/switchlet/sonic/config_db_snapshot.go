// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/host"
	"github.com/redis/go-redis/v9"
)

type vlanCommand struct{ *redis.Cmd }

// A replay after a lost apply reply could return a validation conflict and hide
// the first attempt's applied-but-unsaved changes. Let the caller reconcile.
func (*vlanCommand) NoRetry() bool { return true }

// The full CONFIG_DB stays in memory only. Durable/RPC data contains target
// membership and SHA-256 fingerprints, never unrelated fields or credentials.
type vlanChangeDB map[string]map[string]string

func vlanChangeHash(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func vlanAuthorityHash(db vlanChangeDB) string {
	data, _ := json.Marshal(db)
	return vlanChangeHash(data)
}

func (m *SonicBackend) vlanChangeSnapshot(ctx context.Context) (vlanChangeDB, string, error) {
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	rdb, err := m.ConnectContext(ctx, "CONFIG_DB")
	if err != nil {
		return nil, "", err
	}
	cmd := &vlanCommand{redis.NewCmd(ctx, "eval", vlanChangeReadScript, 0)}
	if err := rdb.Process(ctx, cmd); err != nil {
		return nil, "", fmt.Errorf("CONFIG_DB snapshot failed: %w", err)
	}
	raw, err := cmd.Text()
	if err != nil {
		return nil, "", err
	}
	var rows []struct {
		Key    string            `json:"key"`
		Fields map[string]string `json:"fields"`
	}
	if err := json.Unmarshal([]byte(raw), &rows); err != nil {
		return nil, "", fmt.Errorf("invalid CONFIG_DB snapshot")
	}
	db := make(vlanChangeDB, len(rows))
	for _, row := range rows {
		db[row.Key] = row.Fields
	}
	return db, raw, nil
}

func (m *SonicBackend) casVLANChange(ctx context.Context, raw string, from, to vlanChangeDB) (bool, error) {
	if err := m.artifactAdmission(ctx); err != nil {
		return false, err
	}
	if bypass, _ := ctx.Value(hostCASKey{}).(bool); !bypass {
		if err := host.CheckPending(m.hostJournalDir); err != nil {
			return false, err
		}
	}
	type delta struct {
		Key    string            `json:"key"`
		Remove []string          `json:"remove"`
		Set    map[string]string `json:"set"`
	}
	keys := map[string]bool{}
	for k := range from {
		keys[k] = true
	}
	for k := range to {
		keys[k] = true
	}
	changes := []delta{}
	for k := range keys {
		d := delta{Key: k, Remove: []string{}, Set: map[string]string{}}
		for field := range from[k] {
			if _, ok := to[k][field]; !ok {
				d.Remove = append(d.Remove, field)
			}
		}
		for field, value := range to[k] {
			if old, ok := from[k][field]; !ok || old != value {
				d.Set[field] = value
			}
		}
		sort.Strings(d.Remove)
		if len(d.Remove) > 0 || len(d.Set) > 0 {
			changes = append(changes, d)
		}
	}
	// Remove members before deleting their parent; create the parent first for adds.
	sort.Slice(changes, func(i, j int) bool {
		iParent := strings.HasPrefix(changes[i].Key, "VLAN|")
		jParent := strings.HasPrefix(changes[j].Key, "VLAN|")
		if iParent != jParent {
			if len(to) == 0 {
				return !iParent
			}
			return iParent
		}
		return changes[i].Key < changes[j].Key
	})
	payload, err := json.Marshal(changes)
	if err != nil {
		return false, err
	}
	rdb, err := m.Connect("CONFIG_DB")
	if err != nil {
		return false, err
	}
	cmd := &vlanCommand{redis.NewCmd(ctx, "eval", vlanChangeCASScript, 0, raw, string(payload))}
	if err := rdb.Process(ctx, cmd); err != nil {
		return false, err
	}
	value, err := cmd.Int64()
	if err != nil {
		return false, err
	}
	if value != 0 && value != 1 {
		return false, fmt.Errorf("invalid CAS response")
	}
	return value == 1, nil
}
