// SPDX-License-Identifier: Apache-2.0

package switchlet

import (
	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

// checkSecretValue stands in for every value of the switch's Secret in
// CheckSwitchConfig. It is a valid SNMP community and passphrase.
const checkSecretValue = "not-a-real-secret-value"

// CheckSwitchConfig reports, away from the switch, why the switchlet would
// refuse sc: it runs Translate, which the switchlet runs before it applies a
// generation, and returns its error. An *UnsupportedError names every part
// the switchlet does not apply; any other error is the first one found.
//
// It cannot see what only the switch knows (its routing mode, its journals)
// and does not read the switch's Secret: a missing or invalid value is not
// found here.
func CheckSwitchConfig(sc *api.SwitchConfig) error {
	secrets := &SecretValues{Values: map[string][]byte{}}
	for _, k := range ReferencedSecretKeys(&sc.Spec) {
		secrets.Values[k] = []byte(checkSecretValue)
	}
	_, err := Translate(sc, 0, secrets)
	return err
}
