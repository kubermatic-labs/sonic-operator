// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"path/filepath"
	"testing"

	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/kubermatic-labs/sonic-operator/internal/enrollment"
)

// With enrollment the provisioning server issues credentials to
// unauthenticated clients; a client that sends its headers or body slowly
// must not hold a connection forever. Without enrollment
// (--enable-enrollment off) the server keeps its earlier settings.
func TestProvisioningServerTimeouts(t *testing.T) {
	dir := t.TempDir()
	onieConfig := filepath.Join(dir, "onie.json")
	if err := os.WriteFile(onieConfig, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}

	srv, err := setupProvisioningServer(":0", dir, onieConfig, "", "configmap", "", nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if srv.ReadHeaderTimeout != 0 || srv.ReadTimeout != 0 || srv.IdleTimeout != 0 || srv.WriteTimeout != 0 {
		t.Fatalf("without enrollment: ReadHeaderTimeout=%v ReadTimeout=%v IdleTimeout=%v WriteTimeout=%v; want the earlier defaults (none)",
			srv.ReadHeaderTimeout, srv.ReadTimeout, srv.IdleTimeout, srv.WriteTimeout)
	}

	c := fake.NewClientBuilder().Build()
	srv, err = setupProvisioningServer(":0", dir, onieConfig, "", "configmap", "", nil, nil,
		enrollment.NewServer(c, c, enrollment.Options{Requester: "system:serviceaccount:test:provisioning"}))
	if err != nil {
		t.Fatal(err)
	}
	if srv.ReadHeaderTimeout <= 0 || srv.ReadTimeout <= 0 || srv.IdleTimeout <= 0 {
		t.Fatalf("with enrollment: ReadHeaderTimeout=%v ReadTimeout=%v IdleTimeout=%v; want all set", srv.ReadHeaderTimeout, srv.ReadTimeout, srv.IdleTimeout)
	}
	if srv.WriteTimeout != 0 {
		t.Fatalf("WriteTimeout=%v would cut off ONIE image downloads", srv.WriteTimeout)
	}
}
