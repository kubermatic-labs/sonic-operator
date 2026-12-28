// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"errors"
	"fmt"
)

// errFRRMigrationRemoved answers a pending FRR migration of an earlier
// release. The migration restarted bgp.service, so it is neither finished nor
// undone here, and it blocks every network write until the switch is
// installed again.
var errFRRMigrationRemoved = errors.New("a switchlet of an earlier release left a change of the FRR mode unfinished, and this release cannot finish it; install the switch again")

// Empty mode is the legacy forward receipt convention.
func frrMigrationMode(mode ...string) string {
	if len(mode) > 0 && mode[0] != "" {
		return mode[0]
	}
	return "Unified"
}

func frrMigrationDesired(mode ...string) vlanChangeDB {
	if frrMigrationMode(mode...) == "Traditional" {
		return vlanChangeDB{"DEVICE_METADATA|localhost": {"frr_mgmt_framework_config": "false", "docker_routing_config_mode": "separated"}}
	}
	return vlanChangeDB{"DEVICE_METADATA|localhost": {"frr_mgmt_framework_config": "true", "docker_routing_config_mode": "unified"}}
}

func frrMigrationModeUpdate(key, field, before, after string) bool {
	if key != "DEVICE_METADATA|localhost" {
		return false
	}
	switch field {
	case "frr_mgmt_framework_config":
		return ((before == "" || before == "false") && after == "true") || (before == "true" && after == "false")
	case "docker_routing_config_mode":
		return ((before == "" || before == "separated") && after == "unified") || (before == "unified" && after == "separated")
	default:
		return false
	}
}

// RoutingMode returns the routing configuration framework CONFIG_DB is set
// to: Unified (frrcfgd) or Traditional (bgpcfgd), or "" when its fields name
// neither consistently. It reads only the configuration, not the daemons.
func (m *SonicBackend) RoutingMode(ctx context.Context) (string, error) {
	const key = "DEVICE_METADATA|localhost"
	rdb, err := m.ConnectContext(ctx, "CONFIG_DB")
	if err != nil {
		return "", err
	}
	meta, err := rdb.HGetAll(ctx, key).Result()
	if err != nil {
		return "", fmt.Errorf("read %s: %w", key, err)
	}
	if len(meta) == 0 {
		return "", fmt.Errorf("CONFIG_DB has no %s", key)
	}
	return routingMode(meta), nil
}

func routingMode(meta map[string]string) string {
	if frrMigrationTraditional(vlanChangeDB{"DEVICE_METADATA|localhost": meta}) {
		return "Traditional"
	}
	for field, want := range frrMigrationDesired("Unified")["DEVICE_METADATA|localhost"] {
		if meta[field] != want {
			return ""
		}
	}
	return "Unified"
}

func frrMigrationTraditional(db vlanChangeDB) bool {
	meta := db["DEVICE_METADATA|localhost"]
	return meta != nil && (meta["frr_mgmt_framework_config"] == "" || meta["frr_mgmt_framework_config"] == "false") && (meta["docker_routing_config_mode"] == "" || meta["docker_routing_config_mode"] == "separated")
}
