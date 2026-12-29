// SPDX-License-Identifier: Apache-2.0

package types

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
)

// KindBreakout is the kind of a port breakout in a SwitchConfig delivery. Its
// spec is a PortBreakoutRequest. It has no claim: a layout is changed, never
// deleted, and a generation without it leaves the ports as they are.
const KindBreakout = "Breakout"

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

// DecodePortBreakout decodes the spec of a Breakout entry.
func DecodePortBreakout(spec []byte) (PortBreakoutRequest, error) {
	var r PortBreakoutRequest
	d := json.NewDecoder(bytes.NewReader(spec))
	d.DisallowUnknownFields()
	if err := d.Decode(&r); err != nil {
		return r, fmt.Errorf("invalid port breakout: %w", err)
	}
	if _, err := d.Token(); err != io.EOF {
		return r, fmt.Errorf("invalid port breakout: more than one JSON value")
	}
	if r.Port == "" || r.Mode == "" || r.ChildAdminState != "up" && r.ChildAdminState != "down" {
		return r, fmt.Errorf("invalid port breakout: port, mode and childAdminState (up or down) are required")
	}
	return r, nil
}
