// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"net"
	"net/netip"
	"strconv"
	"strings"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

func networkEndpoint(sw *api.Switch) string {
	host := strings.ToLower(strings.TrimSuffix(sw.Spec.Management.Host, "."))
	if ip, err := netip.ParseAddr(host); err == nil {
		host = ip.Unmap().String()
	}
	port := sw.Spec.Management.Port
	if n, err := strconv.Atoi(port); err == nil {
		port = strconv.Itoa(n)
	}
	return net.JoinHostPort(host, port)
}
