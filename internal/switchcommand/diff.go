// SPDX-License-Identifier: Apache-2.0

package switchcommand

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// DiffState is the state of one entry of a Diff.
type DiffState string

const (
	// DiffInSync: the running configuration matches the entry.
	DiffInSync DiffState = "InSync"
	// DiffDrifted: the entry exists on the switch and differs.
	DiffDrifted DiffState = "Drifted"
	// DiffMissing: the entry does not exist on the switch.
	DiffMissing DiffState = "Missing"
	// DiffError: the switch could not read the entry.
	DiffError DiffState = "Error"
)

// DiffReport is the output of the Diff command: the switch's SwitchConfig as
// the switchlet translates it, compared entry by entry with the running
// configuration.
type DiffReport struct {
	SwitchConfig      string `json:"switchConfig"`
	Generation        int64  `json:"generation"`
	AppliedGeneration int64  `json:"appliedGeneration"`
	// NotTranslated is set when the switchlet cannot translate the
	// SwitchConfig; Entries is empty then.
	NotTranslated string      `json:"notTranslated,omitempty"`
	Entries       []DiffEntry `json:"entries,omitempty"`
	// ExtraClaims are configuration the switch owns that the desired
	// generation does not contain.
	ExtraClaims []string `json:"extraClaims,omitempty"`
}

// DiffEntry compares one entry.
type DiffEntry struct {
	Source   string          `json:"source"`
	Kind     string          `json:"kind"`
	OwnerID  string          `json:"ownerID"`
	State    DiffState       `json:"state"`
	Message  string          `json:"message,omitempty"`
	Desired  json.RawMessage `json:"desired,omitempty"`
	Observed json.RawMessage `json:"observed,omitempty"`
}

// InSync reports whether every entry is in sync and nothing extra is owned.
func (r *DiffReport) InSync() bool {
	if r.NotTranslated != "" || len(r.ExtraClaims) > 0 {
		return false
	}
	for _, e := range r.Entries {
		if e.State != DiffInSync {
			return false
		}
	}
	return true
}

// Redacted is what Redact puts in place of a secret value.
const Redacted = "<redacted>"

// secretKey reports whether a JSON key may hold a secret. Command output is
// readable by everyone who may read the SwitchCommand, so secret values
// never go into it, also not in a diff.
func secretKey(k string) bool {
	k = strings.ToLower(k)
	for _, s := range []string{"password", "passwd", "secret", "community", "token", "authkey", "privkey", "sharedkey", "tacacskey", "radiuskey"} {
		if strings.Contains(k, s) {
			return true
		}
	}
	return k == "key" || strings.HasSuffix(k, "_key")
}

// Redact replaces the values of keys that may hold secrets. A document that
// is not JSON is dropped.
func Redact(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return nil
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return json.RawMessage(fmt.Sprintf("%q", "<not JSON, not shown>"))
	}
	out, err := json.Marshal(redact(v))
	if err != nil {
		return nil
	}
	return out
}

func redact(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, val := range t {
			if secretKey(k) {
				out[k] = Redacted
				continue
			}
			out[k] = redact(val)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, val := range t {
			out[i] = redact(val)
		}
		return out
	}
	return v
}

// Flatten turns a JSON document into path/value pairs, for a line diff.
func Flatten(raw json.RawMessage) map[string]string {
	out := map[string]string{}
	if len(raw) == 0 {
		return out
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		out[""] = string(raw)
		return out
	}
	flatten("", v, out)
	return out
}

func flatten(prefix string, v any, out map[string]string) {
	switch t := v.(type) {
	case map[string]any:
		if len(t) == 0 {
			out[prefix] = "{}"
		}
		for _, k := range slices.Sorted(maps.Keys(t)) {
			p := k
			if prefix != "" {
				p = prefix + "." + k
			}
			flatten(p, t[k], out)
		}
	case []any:
		if len(t) == 0 {
			out[prefix] = "[]"
		}
		for i, val := range t {
			flatten(fmt.Sprintf("%s[%d]", prefix, i), val, out)
		}
	default:
		b, _ := json.Marshal(t)
		out[prefix] = string(b)
	}
}
