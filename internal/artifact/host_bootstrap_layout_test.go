// SPDX-License-Identifier: Apache-2.0
package artifact

import (
	"testing"

	"github.com/kubermatic-labs/sonic-operator/internal/agent/host"
)

// fleetV2Config is the FleetHostV2 recovery configuration as installed,
// spelled out so that the tests pin its bytes.
func fleetV2Config() []byte {
	return []byte(`{"journalDir":"/host/sonic-operator-host-journal","redisAddress":"127.0.0.1:6379","vlanJournalDir":"/host/sonic-operator-vlan-journal","breakoutJournalDir":"/host/sonic-operator-breakout-journal","networkJournalDir":"/host/sonic-operator-network-journal","transactionJournalDir":"/host/sonic-operator-transaction-journal"}`)
}

func hostBootstrapV2Fixture(t *testing.T) Bundle {
	t.Helper()
	b := bootstrapFixture(t)
	b.Bootstrap.HostRecovery = hostBootstrapFixture(t)
	b.Agent = &AgentOptions{BindAddress: "0.0.0.0", Port: 50051, HostGuard: true}
	b.Bootstrap.HostRecovery.Binary = b.Bootstrap.Supervisor
	b.Bootstrap.HostRecovery.BinarySHA256 = b.Bootstrap.SupervisorSHA256
	b.Bootstrap.HostRecovery.JournalLayout = "FleetHostV2"
	b.Bootstrap.HostRecovery.ConfigSHA256 = Digest(fleetV2Config())
	return b
}

func TestHostBootstrapLayoutValidation(t *testing.T) {
	v1, _ := host.EncodeRecoveryConfig(host.FleetRecoveryConfig())
	for name, c := range map[string]struct {
		layout, config string
		ok             bool
	}{
		"FleetHostV1":               {"FleetHostV1", Digest(v1), true},
		"FleetHostV2":               {"FleetHostV2", Digest(fleetV2Config()), true},
		"V1 layout with V2 config":  {"FleetHostV1", Digest(fleetV2Config()), false},
		"V2 layout with V1 config":  {"FleetHostV2", Digest(v1), false},
		"unknown layout":            {"FleetHostV3", Digest(fleetV2Config()), false},
		"V2 layout, foreign config": {"FleetHostV2", Digest([]byte(`{"transactionJournalDir":"/var/lib/sonic-operator-txn"}`)), false},
	} {
		t.Run(name, func(t *testing.T) {
			h := hostBootstrapFixture(t)
			h.JournalLayout, h.ConfigSHA256 = c.layout, c.config
			if err := h.Validate(true); (err == nil) != c.ok {
				t.Fatalf("validation: %v, want ok=%t", err, c.ok)
			}
		})
	}
}
