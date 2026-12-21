// SPDX-License-Identifier: Apache-2.0

// Command artifactunit prints the systemd units the artifact lifecycle
// generates, for the VLAB scenarios 080-upgrade.sh and 082-fleet-install.sh.
// A switch's seed agent must run from exactly the unit the agent and the
// supervisor generate, so the scenarios take the bytes from here instead of
// copying the template. It also prints the fixed identities of the host
// recovery suite and checks a measured host profile, so that a SwitchArtifact
// declares exactly what the switch will verify.
//
//	artifactunit agent < options.json   the agent unit for SwitchArtifact spec.agent
//	artifactunit supervisor             the supervisor unit
//	artifactunit host-recovery LAYOUT   JSON: the service, timer and config SHA-256 of
//	                                    bootstrap.hostRecovery and the config itself
//	artifactunit profile < profile.json checks a host profile as the switch does
//	                                    (host.ValidateNativeProfile)
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"

	"github.com/kubermatic-labs/sonic-operator/internal/agent/host"
	"github.com/kubermatic-labs/sonic-operator/internal/artifact"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "artifactunit:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 2 && args[0] == "host-recovery" {
		return hostRecovery(args[1])
	}
	if len(args) != 1 {
		return fmt.Errorf("usage: artifactunit agent|supervisor|profile|host-recovery LAYOUT")
	}
	switch args[0] {
	case "profile":
		raw, err := io.ReadAll(io.LimitReader(os.Stdin, 1<<20))
		if err != nil {
			return err
		}
		if _, err := host.ValidateNativeProfile(raw); err != nil {
			return fmt.Errorf("the host profile is refused by host.ValidateNativeProfile: %w", err)
		}
		return nil
	case "agent":
		var o artifact.AgentOptions
		dec := json.NewDecoder(os.Stdin)
		dec.DisallowUnknownFields()
		if err := dec.Decode(&o); err != nil {
			return fmt.Errorf("decode agent options: %w", err)
		}
		unit, err := artifact.AgentUnit(o)
		if err != nil {
			return err
		}
		_, err = os.Stdout.Write(unit)
		return err
	case "supervisor":
		_, err := os.Stdout.WriteString(artifact.SupervisorUnit)
		return err
	}
	return fmt.Errorf("unknown unit %q", args[0])
}

// hostRecovery prints the fixed identities bootstrap.hostRecovery declares
// for a fleet journal layout, and the recovery configuration the switch gets.
func hostRecovery(layout string) error {
	cfg, err := host.EncodeFleetRecoveryConfig(layout)
	if err != nil {
		return fmt.Errorf("unknown fleet journal layout %q", layout)
	}
	return json.NewEncoder(os.Stdout).Encode(map[string]string{
		"serviceSHA256": artifact.Digest(host.RecoveryServiceUnit()),
		"timerSHA256":   artifact.Digest(host.RecoveryTimerUnit()),
		"configSHA256":  artifact.Digest(cfg),
		"config":        string(cfg),
	})
}
