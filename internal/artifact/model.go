// SPDX-License-Identifier: Apache-2.0
// Package artifact implements the bounded lifecycle of a switchlet release: the
// request of the running switchlet, and the independent supervisor that installs
// the release, waits for its proof, and otherwise restores the previous one.
package artifact

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"regexp"
)

const MaxBundleBytes = 128 << 20

var (
	shaPattern   = regexp.MustCompile(`^[a-f0-9]{64}$`)
	tokenPattern = regexp.MustCompile(`^[a-f0-9]{32}$`)
)

// UnitOptions are the options of the generated switchlet unit.
type UnitOptions struct {
	HostGuard bool `json:"hostGuard,omitempty"`
	noListener
	// Transactions runs SwitchConfig generations through the transaction
	// engine (--switchconfig-transactions) with the fixed journal
	// host.FleetTransactionJournalDir of the FleetHostV2 layout.
	Transactions bool `json:"switchConfigTransactions,omitempty"`
	// Ownership keeps the local ownership record at the fixed
	// OwnershipFile (--switchconfig-ownership-file).
	Ownership bool `json:"switchConfigOwnership,omitempty"`
	// ContainerAccess gives the switchlet the switch's Docker Engine API socket
	// ContainerSocket (--sonic-container-socket).
	ContainerAccess bool `json:"sonicContainerAccess,omitempty"`
	// WriteCeiling is rendered as --write-ceiling.
	WriteCeiling []string `json:"writeCeiling,omitempty"`
	// Switchlet holds the options of the enrollment.
	Switchlet *SwitchletOptions `json:"switchlet,omitempty"`
}

// noListener are the empty listener fields that every earlier release hashed
// into the identity of a bundle. Without them the identity of an installed
// release would change, and the supervisor refuses an identity that changes
// without a new generation. Never set them.
type noListener struct {
	BindAddress string `json:"bindAddress"`
	Port        int    `json:"port"`
}

// Fixed switch paths of the typed switchlet options. The ownership record lives on
// /host, which survives a SONiC image change; /var/lib is in the overlay of the
// running image. The transaction journal is host.FleetTransactionJournalDir,
// the journal the FleetHostV2 watchdog watches. None is configurable, like the
// other journals of the generated unit, so that every switch of the fleet and
// its rollback watchdog agree on them.
const (
	OwnershipDir    = "/host/sonic-operator-switchconfig-ownership"
	OwnershipFile   = OwnershipDir + "/ownership.json"
	ContainerSocket = "/var/run/docker.sock"
)

type File struct {
	Slot   string `json:"slot"`
	SHA256 string `json:"sha256"`
	// Data is transport-only. Never serialize a Bundle into an ownership journal.
	Data []byte `json:"data,omitempty"`
}

// Bundle is a release that the switchlet of a switch installed by ZTP requested
// (switchlet_request.go). Its JSON is hashed into Identity.
type Bundle struct {
	// Provisioned is always set; it is part of the identity.
	Provisioned bool         `json:"provisioned,omitempty"`
	Owner       string       `json:"owner"`
	Target      string       `json:"target"`
	Generation  int64        `json:"generation"`
	Baseline    string       `json:"baseline"`
	Files       []File       `json:"files"`
	Unit        *UnitOptions `json:"unit,omitempty"`
}
type Result struct {
	Reason        string `json:"reason,omitempty"`
	Configuration bool   `json:"configuration"`
	Runtime       bool   `json:"runtime"`
	Persistence   bool   `json:"persistence"`
	Phase         string `json:"phase"`
	Token         string `json:"token,omitempty"`
	Identity      string `json:"identity,omitempty"`
}

func Digest(b []byte) string { sum := sha256.Sum256(b); return hex.EncodeToString(sum[:]) }
func (b Bundle) Identity() string {
	data, _ := json.Marshal(b.WithoutContent())
	return Digest(data)
}

// WithoutContent copies all metadata without mutating caller-owned payloads.
func (b Bundle) WithoutContent() Bundle {
	b.Files = append([]File(nil), b.Files...)
	for i := range b.Files {
		b.Files[i].Data = nil
	}
	return b
}

// The two files of a release: the binary, which the bundle carries, and the
// unit, which the supervisor generates from the installed one.
const (
	slotBinary = "SwitchletBinary"
	slotUnit   = "SwitchletUnit"
)

// destination is where a slot is installed. Nothing on the wire or in a journal
// can name another path.
func destination(slot string) (string, fs.FileMode, error) {
	switch slot {
	case slotBinary:
		return switchletBinaryPath, 0755, nil
	case slotUnit:
		return switchletUnitPath, 0644, nil
	}
	return "", 0, fmt.Errorf("unsupported artifact slot")
}

// Validate checks everything about a release that does not depend on the
// switch, including its content.
func (b Bundle) Validate() error {
	if !b.Provisioned || b.Unit == nil || b.Unit.Switchlet == nil {
		return fmt.Errorf("a release is a switchlet that the switch itself requested")
	}
	if b.Owner == "" || len(b.Owner) > 256 || b.Target == "" || len(b.Target) > 1024 || b.Generation < 1 || b.Baseline == "" || len(b.Baseline) > 256 {
		return fmt.Errorf("artifact ownership and baseline required")
	}
	if len(b.Files) != 1 || b.Files[0].Slot != slotBinary {
		return fmt.Errorf("a switchlet bundle carries exactly the slot SwitchletBinary")
	}
	f := b.Files[0]
	if !shaPattern.MatchString(f.SHA256) || len(f.Data) == 0 || Digest(f.Data) != f.SHA256 {
		return fmt.Errorf("artifact content verification failed")
	}
	if len(f.Data) > MaxBundleBytes {
		return fmt.Errorf("artifact bundle too large")
	}
	_, err := SwitchletUnit(*b.Unit)
	return err
}
