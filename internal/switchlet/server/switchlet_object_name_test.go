// SPDX-License-Identifier: Apache-2.0

package server

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/enrollment"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet"
)

// A switch enrolled at a generation whose objects have the generation in their
// name reads its SwitchConfig, confirms, reports and renews its Lease under that
// name, with the access the approver grants for it.
func TestSwitchletUsesTheObjectsOfItsGeneration(t *testing.T) {
	e := newSwitchletEnv(t, "sl-named", switchletEnvOptions{objectName: "sl-named-g1"})
	gen := e.setSpec(vrfs("Vrf-red"))
	e.run()
	eventually(t, "the generation applied", func() bool { return e.switchConfig().Status.AppliedGeneration == gen })
	if name := e.switchConfig().Name; name != "sl-named-g1" {
		t.Fatalf("the test read SwitchConfig %s", name)
	}
	eventually(t, "the Lease renewed", func() bool {
		lease := &coordinationv1.Lease{}
		key := client.ObjectKey{Namespace: switchletTestNamespace, Name: "sl-named-g1"}
		return e.admin.Get(t.Context(), key, lease) == nil && lease.Spec.RenewTime != nil
	})
}

// The name of the objects belongs to the identity of the certificate, not to
// the bootstrap: ZTP may have written the one of the next generation already.
func TestCertifiedObjects(t *testing.T) {
	f := newEnrollFixture(t)
	f.ztp()
	if _, err := f.enroll(500 * time.Millisecond); err == nil {
		t.Fatal("enrolled without an approval")
	}
	f.issue(f.csrs()[0].Name, time.Now().Add(time.Hour))
	creds, err := f.enroll(10 * time.Second)
	if err != nil {
		t.Fatal(err)
	}
	identity := v1alpha1.SwitchIdentityUsername("leaf-1", "uid-leaf-1", 1)
	b, err := switchlet.LoadBootstrap(f.o.BootstrapFile)
	if err != nil {
		t.Fatal(err)
	}
	next := *b
	next.Username, next.ObjectName = v1alpha1.SwitchIdentityUsername("leaf-1", "uid-leaf-1", 2), "leaf-1-g2"
	check := func(what string, creds *switchlet.Credentials, b *enrollment.Bootstrap, want string) {
		t.Helper()
		username, objects, err := certifiedObjects(creds, b)
		if err != nil || username != identity || objects != want {
			t.Fatalf("%s: %s, %s, %v; want %s, %s", what, username, objects, err, identity, want)
		}
	}
	check("own bootstrap", creds, b, "leaf-1-g1")
	check("bootstrap of the next generation", creds, &next, "leaf-1-g1")

	// Before the next certificate is installed both names are known.
	if err := creds.SetObjectName(next.Username, next.ObjectName); err != nil {
		t.Fatal(err)
	}
	restarted, err := switchlet.OpenCredentials(f.o.CredentialsDir)
	if err != nil {
		t.Fatal(err)
	}
	check("after a restart before the next certificate", restarted, &next, "leaf-1-g1")

	// A certificate of v0.2.0-beta.1: nothing is recorded, and the bootstrap
	// names no objects or is the one of the next generation.
	record := filepath.Join(f.o.CredentialsDir, "object-names.json")
	if err := os.Remove(record); err != nil {
		t.Fatal(err)
	}
	legacy := *b
	legacy.ObjectName = ""
	check("certificate of an earlier release", creds, &legacy, "leaf-1")
	check("certificate of an earlier release and the next bootstrap", creds, &next, "leaf-1")

	// What cannot be read is no guess.
	if err := os.WriteFile(record, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := certifiedObjects(creds, b); err == nil {
		t.Fatal("an unreadable record was taken for none")
	}
}
