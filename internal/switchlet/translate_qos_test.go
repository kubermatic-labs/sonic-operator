// SPDX-License-Identifier: Apache-2.0

package switchlet

import (
	"errors"
	"slices"
	"strings"
	"testing"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
)

// An egress table cannot be sent: the switchlet would write it as ingress.
func TestTranslateRefusesEgressACL(t *testing.T) {
	sc := vlanSwitchConfig()
	table := api.SwitchConfigACLTable{Name: "OUT", Family: "IPv4", Stage: "Egress", DefaultAction: "Drop", Rules: []api.ACLRule{}}
	sc.Spec.ACLTables = []api.SwitchConfigACLTable{table}
	var u *UnsupportedError
	if _, err := Translate(sc, 0, nil); !errors.As(err, &u) || !slices.Equal(u.Parts, []string{"aclTables[OUT].stage Egress"}) {
		t.Fatalf("egress table: %v", err)
	}
	sc.Spec.ACLTables[0].Stage = "Ingress"
	d, err := Translate(sc, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	// The table names no interface, so it stays unbound.
	if !slices.Contains(d.Ownership.Claims, swtypes.ClaimID("ACLPolicy", OwnerID("ACLPolicy", "OUT"))) || slices.ContainsFunc(d.Entries, func(e swtypes.SwitchConfigEntry) bool { return e.Network.Kind == "ACLBinding" }) {
		t.Fatalf("claims: %v", d.Ownership.Claims)
	}
}

// Sections and bindings that hold nothing send nothing.
func TestTranslateEmptyTrafficSections(t *testing.T) {
	sc := vlanSwitchConfig()
	want, err := Translate(sc, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	sc.Spec.QoS, sc.Spec.Buffers = &api.SwitchConfigQoS{}, &api.SwitchConfigBuffers{}
	sc.Spec.Ports[0].QoS, sc.Spec.Ports[0].Buffers = &api.SwitchConfigPortQoS{}, &api.SwitchConfigPortBuffers{}
	got, err := Translate(sc, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Entries) != len(want.Entries) || !slices.Equal(got.Ownership.Claims, want.Ownership.Claims) {
		t.Fatalf("empty sections changed the delivery: %v", got.Ownership.Claims)
	}
	// The kinds are written now, so a dropped object is deleted.
	for _, kind := range []string{"ACLPolicy", "ACLBinding", "QoSMap", "Scheduler", "QoSBinding", "BufferPool", "BufferProfile", "BufferPG", "BufferQueue"} {
		if slices.ContainsFunc(got.Ownership.Claims, func(c string) bool { return strings.HasPrefix(c, kind+"/") }) {
			t.Errorf("%s is claimed", kind)
		}
	}
}
