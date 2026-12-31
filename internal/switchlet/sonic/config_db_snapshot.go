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

// configDBDelta is the change of one row in vlanChangeCASScript.
type configDBDelta struct {
	Key    string            `json:"key"`
	Remove []string          `json:"remove"`
	Set    map[string]string `json:"set"`
}

// sortConfigDBDeltas orders the rows of one atomic change. SONiC's daemons get
// one event per row, in this order. Members go before the parent that is
// removed and after the one that is created.
func sortConfigDBDeltas(changes []configDBDelta, removal bool) {
	sort.Slice(changes, func(i, j int) bool {
		if a, b := frrParentRank(changes[i]), frrParentRank(changes[j]); a != b {
			return a < b
		}
		iParent := strings.HasPrefix(changes[i].Key, "VLAN|")
		jParent := strings.HasPrefix(changes[j].Key, "VLAN|")
		if iParent != jParent {
			if removal {
				return !iParent
			}
			return iParent
		}
		return changes[i].Key < changes[j].Key
	})
}

// frrParentRank puts the rows that frrcfgd needs for others before every other
// row when they are set, and after every other row when they are removed or
// advertise-all-vni is turned off: a BGP instance, then its address families
// and the prefix sets.
//
// frrcfgd ignores the rows of a BGP instance or prefix set that it does not
// have, also their removal: such a row stays in its cache and in FRR, and when
// the row is written again, as a transaction does after a rollback, frrcfgd
// sees no change and configures nothing. FRR refuses "no rd" in the same way
// once advertise-all-vni is off.
//
// The other tables need no rank. A route map does not need the community set it
// names. A neighbor is set after its address families: FRR refuses those first,
// and frrcfgd sends the unicast ones again with the neighbor. It does not do so
// for EVPN, which the switchlet therefore only adds to an existing neighbor.
//
// An existing neighbor that is only enabled comes last: a rollback can put back
// its filters and L2VNIs in the same change.
func frrParentRank(d configDBDelta) int {
	if strings.HasPrefix(d.Key, bgpNeighborTable) && len(d.Remove) == 0 && len(d.Set) == 1 && d.Set[bgpAdminStatus] == bgpAdminUp {
		return 3
	}
	rank := 0
	switch {
	case strings.HasPrefix(d.Key, "BGP_GLOBALS|"):
		rank = 2
	case strings.HasPrefix(d.Key, "BGP_GLOBALS_AF|"), strings.HasPrefix(d.Key, "PREFIX_SET|"):
		rank = 1
	}
	if len(d.Set) > 0 && d.Set["advertise-all-vni"] != "false" {
		return -rank
	}
	return rank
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
	keys := map[string]bool{}
	for k := range from {
		keys[k] = true
	}
	for k := range to {
		keys[k] = true
	}
	changes := []configDBDelta{}
	for k := range keys {
		d := configDBDelta{Key: k, Remove: []string{}, Set: map[string]string{}}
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
	sortConfigDBDeltas(changes, len(to) == 0)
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
