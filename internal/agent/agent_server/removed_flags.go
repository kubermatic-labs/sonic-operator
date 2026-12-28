// SPDX-License-Identifier: Apache-2.0

package agent_server

const noListener = "remove it; the agent opens no port any more, it fetches the configuration from kube-apiserver"

// removedFlags are the agent flags that went away with push delivery, and
// what to do instead.
var removedFlags = map[string]string{
	"port":               noListener,
	"bind-address":       noListener,
	"tls-cert-file":      noListener,
	"tls-key-file":       noListener,
	"tls-client-ca-file": noListener,
}
