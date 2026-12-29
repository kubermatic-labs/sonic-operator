// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn"
	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
)

const (
	bgpNeighborTable   = "BGP_NEIGHBOR|"
	bgpNeighborAFTable = "BGP_NEIGHBOR_AF|"
	bgpAdminStatus     = "admin_status"
	bgpAdminUp         = "up"
	bgpAdminDown       = "down"
)

// BGPState reads what CONFIG_DB holds of BGP: which peers exist and which of
// them are enabled.
func (m *SonicBackend) BGPState(ctx context.Context) (*swtypes.BGPState, error) {
	if err := m.lockConfigMutex(ctx); err != nil {
		return nil, err
	}
	defer m.configMutex.Unlock()
	db, _, err := m.vlanChangeSnapshot(ctx)
	if err != nil {
		return nil, err
	}
	return bgpState(db), nil
}

func bgpState(db vlanChangeDB) *swtypes.BGPState {
	out := &swtypes.BGPState{Instances: map[string]bool{}, Peers: map[string]string{}, EVPNPeers: map[string]string{}}
	status := func(row map[string]string) string {
		if s := row[bgpAdminStatus]; s != "" {
			return s
		}
		return bgpAdminUp
	}
	for key, row := range db {
		if vrf, ok := strings.CutPrefix(key, "BGP_GLOBALS|"); ok {
			out.Instances[vrf] = true
		} else if peer, ok := strings.CutPrefix(key, bgpNeighborTable); ok {
			out.Peers[peer] = status(row)
		} else if peer, ok := strings.CutSuffix(strings.TrimPrefix(key, bgpNeighborAFTable), "|"+evpnAF); ok && strings.HasPrefix(key, bgpNeighborAFTable) {
			out.EVPNPeers[peer] = status(row)
		}
	}
	return out
}

// peerStopWait bounds the wait for FRR to shut down the sessions that a
// rollback ends, and peerStopUnseen is the wait when FRR cannot be read, as
// in the rollback watchdog, which has no container access.
const (
	peerStopWait   = 3 * time.Second
	peerStopUnseen = time.Second
	peerStopRetry  = 250 * time.Millisecond
)

// peersToStop returns the BGP neighbors that are enabled in from and not in
// to, and whose policy goes with them: the rows of the generation that
// created or completed them. SONiC takes the rows over one at a time, so
// without a shutdown first the session could run on for a moment after its
// filters are gone. A neighbor that is only disabled again needs no step of
// its own.
func peersToStop(from, to vlanChangeDB) []string {
	changed := changedKeys(from, to)
	var out []string
	for key, row := range from {
		peer, ok := strings.CutPrefix(key, bgpNeighborTable)
		if !ok || row[bgpAdminStatus] != bgpAdminUp || to[key][bgpAdminStatus] == bgpAdminUp {
			continue
		}
		if to[key] == nil || slices.ContainsFunc(changed, func(k string) bool { return strings.HasPrefix(k, bgpNeighborAFTable+peer+"|") }) {
			out = append(out, key)
		}
	}
	slices.Sort(out)
	return out
}

// stopRestoredPeers disables the peers that the restore from from to to
// removes, before any other row changes, and waits a bounded time for FRR.
// The wait never fails the rollback. It reports whether it wrote. A restore
// that is interrupted after it finds the peers disabled and goes on.
func (m *SonicBackend) stopRestoredPeers(ctx context.Context, raw string, from, to vlanChangeDB) (bool, error) {
	peers := peersToStop(from, to)
	if len(peers) == 0 {
		return false, nil
	}
	up, down := vlanChangeDB{}, vlanChangeDB{}
	for _, key := range peers {
		up[key] = map[string]string{bgpAdminStatus: bgpAdminUp}
		down[key] = map[string]string{bgpAdminStatus: bgpAdminDown}
	}
	m.configDirty = true
	applied, err := m.casVLANChange(ctx, raw, up, down)
	if err != nil {
		return false, fmt.Errorf("network restore write outcome uncertain: %w", err)
	}
	if !applied {
		return false, fmt.Errorf("CONFIG_DB changed during network restore; retrying")
	}
	m.waitPeersStopped(withContainerAccess(ctx, m.containers), peers)
	return true, nil
}

func (m *SonicBackend) waitPeersStopped(ctx context.Context, peers []string) {
	limit := peerStopWait
	for start := time.Now(); time.Since(start) < limit; {
		config, err := runRoutingRead(ctx, routingBGPConfig)
		if err != nil {
			limit = peerStopUnseen
		} else if frrPeersStopped(string(config), peers) {
			return
		}
		if txn.Backoff(ctx, peerStopRetry) != nil {
			return
		}
	}
}

// frrPeersStopped reports whether FRR's running configuration has every
// peer (BGP_NEIGHBOR keys) shut down, or not at all.
func frrPeersStopped(config string, peers []string) bool {
	running, vrf := map[string]bool{}, ""
	for line := range strings.SplitSeq(config, "\n") {
		f := strings.Fields(line)
		switch {
		case len(f) >= 3 && f[0] == "router" && f[1] == "bgp":
			vrf = "default"
			if len(f) == 5 && f[3] == "vrf" {
				vrf = f[4]
			}
		case len(f) > 0 && line[0] != ' ' && line[0] != '\t':
			vrf = ""
		case vrf != "" && len(f) >= 3 && f[0] == "neighbor":
			key := bgpNeighborTable + vrf + "|" + f[1]
			if _, known := running[key]; !known || f[2] == "shutdown" {
				running[key] = f[2] != "shutdown"
			}
		}
	}
	return !slices.ContainsFunc(peers, func(p string) bool { return running[p] })
}
