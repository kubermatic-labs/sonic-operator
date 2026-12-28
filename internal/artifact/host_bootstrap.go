// SPDX-License-Identifier: Apache-2.0
package artifact

import (
	"encoding/json"
)

func (h *HostRecoveryBootstrap) identity() string {
	if h == nil {
		return ""
	}
	b := Bundle{Bootstrap: &Bootstrap{HostRecovery: h}}.WithoutContent()
	raw, _ := json.Marshal(b.Bootstrap.HostRecovery)
	return Digest(raw)
}
