// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// The files of an FRR migration of an earlier release are only checked: they
// stay in the network journal directory of a switch that ran one.
//
// No FRR plaintext or raw CONFIG_DB in the launch receipt or network.json.
// Before contains only the two original mode fields, including absence.
type frrMigrationReceipt struct {
	Mode          string       `json:"mode,omitempty"`
	Owner         string       `json:"owner"`
	Digest        string       `json:"digest"`
	PreHash       string       `json:"preHash"`
	PostHash      string       `json:"postHash"`
	Before        vlanChangeDB `json:"before"`
	StartHash     string       `json:"startHash"`
	ContainerHash string       `json:"containerHash"`
	ConfigHash    string       `json:"configHash"`
	CandidateHash string       `json:"candidateHash"`
	InputsHash    string       `json:"inputsHash"`
	RoutesHash    string       `json:"routesHash"`
	BackupHash    string       `json:"backupHash"`
}

func frrMigrationStorageRoot(dir string) (*os.Root, error) {
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if err = vlanAuthoritySecure(info, true); err != nil {
		return nil, err
	}
	if info.Mode().Perm()&0700 != 0700 {
		return nil, fmt.Errorf("migration storage requires owner access")
	}
	return os.OpenRoot(dir)
}

func frrMigrationReadFile(root *os.Root, name string, limit int64) ([]byte, error) {
	f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if err = vlanAuthoritySecure(info, false); err != nil {
		return nil, err
	}
	if info.Mode().Perm()&0600 != 0600 {
		return nil, fmt.Errorf("migration file requires owner access")
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || int64(len(data)) > limit {
		return nil, fmt.Errorf("migration file unreadable or oversized")
	}
	return data, nil
}

func frrMigrationValidateStorage(dir string) error {
	root, err := frrMigrationStorageRoot(dir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	d, err := root.Open(".")
	if err != nil {
		return err
	}
	entries, err := d.ReadDir(-1)
	_ = d.Close()
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := strings.TrimSuffix(entry.Name(), ".tmp")
		switch {
		case name == "launch.json", name == "backup.json", name == ".probe", frrMigrationScopedFile(name):
			if _, err := frrMigrationReadFile(root, entry.Name(), 16<<20); err != nil {
				return err
			}
		default:
			return fmt.Errorf("unrecognized or interrupted migration storage entry")
		}
		if entry.Name() == name && strings.HasPrefix(name, "launch-") && frrMigrationScopedFile(name) {
			digest := strings.TrimSuffix(strings.TrimPrefix(name, "launch-"), ".json")
			if err := frrMigrationReceiptFile(filepath.Dir(dir), digest); err != nil {
				return err
			}
		}
	}
	if err := frrMigrationReceiptFile(filepath.Dir(dir)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func frrMigrationScopedFile(name string) bool {
	for _, prefix := range []string{"launch-", "backup-"} {
		if strings.HasPrefix(name, prefix) && strings.HasSuffix(name, ".json") && vlanAuthorityDigestValid(strings.TrimSuffix(strings.TrimPrefix(name, prefix), ".json")) {
			return true
		}
	}
	return false
}

//nolint:gocyclo // Existing safety-check sequence; split only with dedicated tests.
func frrMigrationReceiptFile(journal string, digest ...string) error {
	var receipt frrMigrationReceipt
	if journal == "" {
		return os.ErrNotExist
	}
	root, err := frrMigrationStorageRoot(filepath.Join(journal, "frr-migration"))
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	name, backupName := "launch.json", "backup.json"
	if len(digest) > 0 {
		if !vlanAuthorityDigestValid(digest[0]) {
			return fmt.Errorf("invalid receipt selector")
		}
		name, backupName = "launch-"+digest[0]+".json", "backup-"+digest[0]+".json"
	}
	data, err := frrMigrationReadFile(root, name, 16384)
	if err != nil {
		return err
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if d.Decode(&receipt) != nil || d.Decode(new(any)) != io.EOF {
		return fmt.Errorf("invalid migration receipt")
	}
	if receipt.Owner == "" || len(receipt.Owner) > 256 || receipt.Before == nil || (receipt.Mode != "" && receipt.Mode != "Unified" && receipt.Mode != "Traditional") {
		return fmt.Errorf("invalid migration receipt identity")
	}
	if len(digest) > 0 && receipt.Digest != digest[0] {
		return fmt.Errorf("receipt selector mismatch")
	}
	for _, hash := range []string{receipt.Digest, receipt.PreHash, receipt.PostHash, receipt.StartHash, receipt.ContainerHash, receipt.ConfigHash, receipt.CandidateHash, receipt.InputsHash, receipt.RoutesHash, receipt.BackupHash} {
		if !vlanAuthorityDigestValid(hash) {
			return fmt.Errorf("invalid migration receipt digest")
		}
	}
	for key, fields := range receipt.Before {
		if key != "DEVICE_METADATA|localhost" || len(fields) == 0 {
			return fmt.Errorf("invalid migration before fields")
		}
		for field, value := range fields {
			if !frrMigrationModeUpdate(key, field, value, frrMigrationDesired(receipt.Mode)[key][field]) {
				return fmt.Errorf("invalid migration before fields")
			}
		}
	}
	if receipt.Mode != "" {
		backupName = "backup-" + receipt.Digest + ".json"
	}
	backup, err := frrMigrationReadFile(root, backupName, 16<<20)
	if err != nil || vlanChangeHash(backup) != receipt.BackupHash {
		return fmt.Errorf("migration backup integrity check failed")
	}
	return nil
}
