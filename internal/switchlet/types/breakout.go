// SPDX-License-Identifier: Apache-2.0

package types

// PortBreakoutRequest asks for one breakout mode of a parent port. Port is the
// canonical native SONiC name (Ethernet0), Mode a breakout mode of the
// platform (4x25G[10G]).
type PortBreakoutRequest struct {
	Port string `json:"port"`
	Mode string `json:"mode"`
	// ChildAdminState ("up" or "down") is the admin state of the ports the
	// breakout creates. A port whose name exists before and after keeps its own.
	ChildAdminState string `json:"childAdminState"`
}
