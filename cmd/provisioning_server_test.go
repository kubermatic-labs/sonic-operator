// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"path/filepath"
	"testing"
)

// The provisioning server answers unauthenticated clients; a client that
// sends its headers or body slowly must not hold a connection forever.
func TestProvisioningServerHasTimeouts(t *testing.T) {
	dir := t.TempDir()
	onieConfig := filepath.Join(dir, "onie.json")
	if err := os.WriteFile(onieConfig, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	srv, err := setupProvisioningServer(":0", dir, onieConfig, "", "configmap", "", nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if srv.ReadHeaderTimeout <= 0 || srv.ReadTimeout <= 0 || srv.IdleTimeout <= 0 {
		t.Fatalf("ReadHeaderTimeout=%v ReadTimeout=%v IdleTimeout=%v; want all set", srv.ReadHeaderTimeout, srv.ReadTimeout, srv.IdleTimeout)
	}
}
