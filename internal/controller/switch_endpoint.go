// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"net/netip"
	"strings"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

// managementHost is the normalized management address of sw, for comparing
// two switches.
func managementHost(sw *api.Switch) string {
	host := strings.ToLower(strings.TrimSuffix(sw.Spec.Management.Host, "."))
	if ip, err := netip.ParseAddr(host); err == nil {
		host = ip.Unmap().String()
	}
	return host
}
