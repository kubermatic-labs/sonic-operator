// SPDX-License-Identifier: Apache-2.0

// Command badswitchlet is a switchlet release that does not work, for the lab
// scenario 099-switchlet-upgrade: it carries the protocols that the artifact
// supervisor looks for, so it is installed, and it always exits with an error.
package main

import (
	"fmt"
	"os"

	"github.com/kubermatic-labs/sonic-operator/internal/artifact"
)

func main() {
	fmt.Fprintln(os.Stderr, "this switchlet does not work:", artifact.SwitchletProofProtocol, artifact.SwitchletUpgradeProtocol)
	os.Exit(1)
}
