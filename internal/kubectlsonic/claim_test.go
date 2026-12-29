// SPDX-License-Identifier: Apache-2.0

package kubectlsonic

import (
	"reflect"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

func switchVLAN(name, switchName string, id uint32, policy api.VLANManagementPolicy, members ...api.SwitchVLANMember) *api.SwitchVLAN {
	return &api.SwitchVLAN{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID("uid-" + name)}, Spec: api.SwitchVLANSpec{
		SwitchRef: api.SwitchVLANReference{Name: switchName}, VLANID: id, ManagementPolicy: policy,
		ReconcilePolicy: api.VLANReconcilePolicyOwned, DeletionPolicy: api.VLANDeletionPolicyDelete, Members: members}}
}

func claimable(capabilities ...string) *api.SwitchConfig {
	return &api.SwitchConfig{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "leaf"}, Status: api.SwitchConfigStatus{Driver: &api.SwitchConfigDriverStatus{Capabilities: capabilities}}}
}

// kubectl sonic claim names the members its SwitchVLANs declare, and only with
// --yes. Without it, it shows them and writes nothing.
func TestClaimCommand(t *testing.T) {
	deleting := switchVLAN("deleting", "leaf", 500, api.VLANManagementPolicyManage)
	deleting.Finalizers, deleting.DeletionTimestamp = []string{"test/hold"}, &metav1.Time{Time: time.Now()}
	c := fakeClient(t, leaf(), claimable(api.SwitchConfigCapabilityVLANClaim),
		switchVLAN("a", "leaf", 100, api.VLANManagementPolicyManage, api.SwitchVLANMember{InterfaceName: "Ethernet0", TaggingMode: "untagged"}, api.SwitchVLANMember{InterfaceName: "Ethernet4", TaggingMode: "tagged"}),
		switchVLAN("empty", "leaf", 200, api.VLANManagementPolicyManage),
		deleting,
		switchVLAN("other", "spine", 100, api.VLANManagementPolicyManage),
		switchVLAN("observed", "leaf", 300, api.VLANManagementPolicyObserve),
		switchVLAN("twice-1", "leaf", 400, api.VLANManagementPolicyManage), switchVLAN("twice-2", "leaf", 400, api.VLANManagementPolicyManage))
	try := func(args ...string) (string, error) {
		return plugin(t.Context(), c, time.Now(), false, append(args, "--no-wait")...)
	}
	out, err := try("claim", "leaf", "100", "200")
	if err == nil || !strings.Contains(err.Error(), "--yes") || !strings.Contains(out, "VLAN 100 for SwitchVLAN a (reconcilePolicy Owned, deletionPolicy Delete): Ethernet0 untagged, Ethernet4 tagged\n") ||
		!strings.Contains(out, "VLAN 200 for SwitchVLAN empty (reconcilePolicy Owned, deletionPolicy Delete): no members\n") {
		t.Fatalf("without --yes: %v\n%s", err, out)
	}
	for _, tt := range []struct{ text, vlan string }{
		{"not a VLAN ID", "Vlan100"}, {"not a VLAN ID", "0"}, {"not a VLAN ID", "4095"},
		{"0 SwitchVLANs for VLAN 101", "101"}, {"does not manage VLAN 300", "300"}, {"does not manage VLAN 500", "500"}, {"2 SwitchVLANs for VLAN 400", "400"},
	} {
		if _, err := try("claim", "leaf", "100", tt.vlan, "--yes"); err == nil || !strings.Contains(err.Error(), tt.text) {
			t.Fatalf("%s: %v", tt.vlan, err)
		}
	}
	if _, err := try("claim", "leaf", "100", "100", "--yes"); err == nil || !strings.Contains(err.Error(), "named twice") {
		t.Fatalf("a VLAN named twice: %v", err)
	}
	if _, err := try("run", "leaf", "ClaimVLANs"); err == nil || !strings.Contains(err.Error(), "kubectl sonic claim") {
		t.Fatalf("run: %v", err)
	}
	if err := c.Get(t.Context(), client.ObjectKey{Namespace: ns, Name: "leaf"}, &api.SwitchCommand{}); err == nil {
		t.Fatal("a refused claim wrote the SwitchCommand")
	}
	if _, err := try("claim", "leaf", "100", "200", "--yes"); err != nil {
		t.Fatal(err)
	}
	want := []api.SwitchCommandVLAN{{VLANID: 100, SwitchVLANUID: "uid-a", Members: []api.SwitchCommandVLANMember{{InterfaceName: "Ethernet0", TaggingMode: "untagged"}, {InterfaceName: "Ethernet4", TaggingMode: "tagged"}}}, {VLANID: 200, SwitchVLANUID: "uid-empty"}}
	if r := pending(t, c); r.Command != api.SwitchCommandClaimVLANs || !reflect.DeepEqual(r.VLANs, want) || r.NotAfter == nil {
		t.Fatalf("request %+v", r)
	}
}

// A switchlet that does not report that it knows claims gets none.
func TestClaimNeedsTheCapability(t *testing.T) {
	for name, sc := range map[string]*api.SwitchConfig{
		"an older switchlet": claimable(api.SwitchConfigCapabilityVLANOwnership, api.SwitchConfigCapabilityVLANDeletion),
		"never reported":     {ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "leaf"}},
	} {
		c := fakeClient(t, leaf(), sc, switchVLAN("a", "leaf", 100, api.VLANManagementPolicyManage))
		if _, err := plugin(t.Context(), c, time.Now(), false, "claim", "leaf", "100", "--yes", "--no-wait"); err == nil || !strings.Contains(err.Error(), api.SwitchConfigCapabilityVLANClaim) {
			t.Fatalf("%s: %v", name, err)
		}
		if err := c.Get(t.Context(), client.ObjectKey{Namespace: ns, Name: "leaf"}, &api.SwitchCommand{}); err == nil {
			t.Fatalf("%s: a command was issued", name)
		}
	}
}
