// SPDX-License-Identifier: Apache-2.0

package switchcommand

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// importVersion is the version of the ImportReport format.
const importVersion = 1

// maxImportReport bounds a decompressed ImportReport.
const maxImportReport = 64 << 20

// ImportReport is the output of the Import command: the switch's running
// configuration as specs of the operator's kinds, and every row and field of
// CONFIG_DB that no spec covers. The switch verified each spec: applied, it
// would write nothing to CONFIG_DB.
//
// Values are only in the specs, and never those of the SNMP communities and
// users, passwords and keys, which no spec has a field for. A row that is not
// covered is named by table, key and field, and a reason that names one of its
// values is withheld. Keys and field names are withheld, and the rows counted,
// in tables whose name says that they hold credentials and in tables that are
// neither the operator's nor SONiC's. Table names are always shown.
type ImportReport struct {
	Version int `json:"version"`
	// Objects are in the order in which the switch applies their kinds.
	Objects []ImportObject `json:"objects,omitempty"`
	Gaps    []ImportGap    `json:"gaps,omitempty"`
}

// ImportObject is one object of the operator.
type ImportObject struct {
	// Kind is the switchlet's kind name, such as VLAN for SwitchVLAN.
	Kind string `json:"kind"`
	// Spec is the object's spec without what the switch cannot know:
	// switchRef and managementPolicy, the handle of a SwitchInterface, the
	// peerSwitchRef of a SwitchMLAG and the Secret of the SNMP community
	// (SNMPCommunity). A mapping reference has the name that
	// ImportMappingRef gives the VLAN's SwitchVLANVNI.
	Spec json.RawMessage `json:"spec"`
	// SNMPCommunity: the switch has a community, which the spec has to
	// refer to in a Secret.
	SNMPCommunity bool `json:"snmpCommunity,omitempty"`
	// Rows are the rows and fields of CONFIG_DB that the object covers.
	Rows []ImportRow `json:"rows"`
}

// ImportRow names fields of one CONFIG_DB row.
type ImportRow struct {
	Key    string   `json:"key"`
	Fields []string `json:"fields"`
}

// ImportGap is configuration of one table that no object covers. The rows
// have the same uncovered fields for the same reason.
type ImportGap struct {
	Table string `json:"table"`
	// Keys are the rows' keys without the table. Withheld counts rows whose
	// keys are, or may be, secrets.
	Keys     []string `json:"keys,omitempty"`
	Withheld int      `json:"withheld,omitempty"`
	// Fields are the uncovered fields; empty for a row without fields.
	Fields []string `json:"fields,omitempty"`
	Reason string   `json:"reason"`
}

// ImportMappingRef is the name by which an ImportReport refers to the
// SwitchVLANVNI of a VLAN.
func ImportMappingRef(vlan uint32) string { return fmt.Sprintf("vlan-%d", vlan) }

// ErrImportTooLarge is returned by EncodeImport when the report does not fit
// the limit. It is never cut: a partial report would hide configuration.
var ErrImportTooLarge = errors.New("the import report does not fit the output limit")

// compressedImport is how a report travels that is too large as plain JSON.
type compressedImport struct {
	Gzip string `json:"importReportGzip"`
}

// EncodeImport encodes a report in at most limit bytes: as JSON, or
// compressed when that is too large.
func EncodeImport(r *ImportReport, limit int) ([]byte, error) {
	r.Version = importVersion
	raw, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	raw = append(raw, '\n')
	if len(raw) <= limit {
		return raw, nil
	}
	var buf bytes.Buffer
	w, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	if err != nil {
		return nil, err
	}
	if _, err := w.Write(raw); err != nil {
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	out, err := json.Marshal(compressedImport{Gzip: base64.StdEncoding.EncodeToString(buf.Bytes())})
	if err != nil {
		return nil, err
	}
	out = append(out, '\n')
	if len(out) > limit {
		return nil, fmt.Errorf("%w: %d bytes compressed, the limit is %d", ErrImportTooLarge, len(out), limit)
	}
	return out, nil
}

// DecodeImport reads the output of an Import command.
func DecodeImport(output string) (*ImportReport, error) {
	raw := []byte(output)
	var packed compressedImport
	if err := json.Unmarshal(raw, &packed); err != nil {
		return nil, fmt.Errorf("the output is not an import report (cut at the output limit?): %w", err)
	}
	if packed.Gzip != "" {
		data, err := base64.StdEncoding.DecodeString(packed.Gzip)
		if err != nil {
			return nil, fmt.Errorf("the output is not an import report: %w", err)
		}
		zr, err := gzip.NewReader(bytes.NewReader(data))
		if err != nil {
			return nil, fmt.Errorf("the output is not an import report: %w", err)
		}
		if raw, err = io.ReadAll(io.LimitReader(zr, maxImportReport+1)); err != nil {
			return nil, fmt.Errorf("the output is not an import report: %w", err)
		}
		if len(raw) > maxImportReport {
			return nil, fmt.Errorf("the import report is larger than %d bytes", maxImportReport)
		}
	}
	r := &ImportReport{}
	d := json.NewDecoder(bytes.NewReader(raw))
	// A field this version does not know could be a gap it would not show.
	d.DisallowUnknownFields()
	if err := d.Decode(r); err != nil {
		return nil, fmt.Errorf("the output is not an import report that this kubectl sonic understands: %w", err)
	}
	if r.Version != importVersion {
		return nil, fmt.Errorf("the switch reports import format %d, this kubectl sonic reads format %d; use the kubectl sonic of the switchlet's release", r.Version, importVersion)
	}
	return r, nil
}
