// SPDX-License-Identifier: Apache-2.0

package types

import (
	"fmt"
)

// MaxSwitchConfigEntries bounds one SwitchConfig delivery. It is far above
// what a switch carries and only stops a malformed request early.
const MaxSwitchConfigEntries = 4096

// SwitchConfigDelivery is one SwitchConfig generation sent to the agent. Each
// entry is a request the per-kind Ensure RPC accepts, so the agent dispatches
// it to the same backend, gates and journal as that RPC.
type SwitchConfigDelivery struct {
	SwitchConfigUID string
	Generation      int64
	Entries         []SwitchConfigEntry
}

// SwitchConfigEntry is one entry of a delivery. Source names the object it
// was taken from, as "<kind>/<name>".
type SwitchConfigEntry struct {
	Source  string
	Network *NetworkRequest
}

// SwitchConfigEntryResult is the agent's result for one entry. Attempted is
// false when the request was cancelled before the entry was dispatched.
type SwitchConfigEntryResult struct {
	Source    string
	Attempted bool
	Status    *Status
	Network   *NetworkResult
}

// Failed reports whether the entry was not applied without error.
func (r *SwitchConfigEntryResult) Failed() bool {
	return r == nil || !r.Attempted || (r.Status != nil && r.Status.Code != 0) || r.Network == nil
}

// ValidateSwitchConfigDelivery validates the envelope and every entry with
// the same checks as a single network write. Sources and kind/owner pairs
// must be unique, so one generation never writes the same object twice.
func ValidateSwitchConfigDelivery(d *SwitchConfigDelivery) error {
	if d == nil {
		return fmt.Errorf("switch config delivery required")
	}
	if d.SwitchConfigUID == "" || len(d.SwitchConfigUID) > 256 {
		return fmt.Errorf("switch config UID required (maximum 256 bytes)")
	}
	if d.Generation <= 0 {
		return fmt.Errorf("switch config generation must be positive")
	}
	if len(d.Entries) > MaxSwitchConfigEntries {
		return fmt.Errorf("switch config delivery has more than %d entries", MaxSwitchConfigEntries)
	}
	sources := map[string]bool{}
	owners := map[string]bool{}
	for i, e := range d.Entries {
		if e.Source == "" || len(e.Source) > 512 {
			return fmt.Errorf("entry %d: source required (maximum 512 bytes)", i)
		}
		if sources[e.Source] {
			return fmt.Errorf("entry %d: duplicate source %q", i, e.Source)
		}
		sources[e.Source] = true
		if e.Network == nil {
			return fmt.Errorf("entry %d (%s): network request required", i, e.Source)
		}
		if err := ValidateNetworkRequest(e.Network, true); err != nil {
			return fmt.Errorf("entry %d (%s): %w", i, e.Source, err)
		}
		owner := e.Network.Kind + "/" + e.Network.OwnerID
		if owners[owner] {
			return fmt.Errorf("entry %d (%s): duplicate kind and owner", i, e.Source)
		}
		owners[owner] = true
	}
	return nil
}
