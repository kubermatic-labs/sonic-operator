// SPDX-License-Identifier: Apache-2.0
package artifact

import (
	"os"
	"testing"

	"github.com/kubermatic-labs/sonic-operator/internal/agent/host"
)

func hostBootstrapFixture(t *testing.T) *HostRecoveryBootstrap {
	t.Helper()
	profile, err := os.ReadFile("../../config/agent/profiles/202411.1216684-48c2d4c3e.json")
	if err != nil {
		t.Fatal(err)
	}
	cfg, _ := host.EncodeRecoveryConfig(host.FleetRecoveryConfig())
	binary := []byte("host-recovery-test-binary")
	return &HostRecoveryBootstrap{Binary: binary, BinarySHA256: Digest(binary), Profile: profile, ProfileSHA256: Digest(profile), ServiceSHA256: Digest(host.RecoveryServiceUnit()), TimerSHA256: Digest(host.RecoveryTimerUnit()), ConfigSHA256: Digest(cfg), JournalLayout: "FleetHostV1"}
}
