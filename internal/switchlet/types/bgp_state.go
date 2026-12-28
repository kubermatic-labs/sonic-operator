// SPDX-License-Identifier: Apache-2.0

package types

// BGPState is what CONFIG_DB holds of BGP before a generation is applied.
type BGPState struct {
	// Instances are the VRFs with a BGP instance.
	Instances map[string]bool
	// Peers maps "VRF|ADDRESS" of every BGP neighbor to its admin status,
	// and EVPNPeers those with an EVPN address family to that family's. An
	// absent status is "up": SONiC's default.
	Peers, EVPNPeers map[string]string
}
