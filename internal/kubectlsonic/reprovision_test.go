// SPDX-License-Identifier: Apache-2.0

package kubectlsonic

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet"
)

const foreignFinalizer = "example.com/keep"

var enrolledAt = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

// movedSwitch is a switch reinstalled for provisioning generation 2, whose
// switchlet applied a SwitchConfig created after the enrollment.
func movedSwitch() (*api.Switch, *api.SwitchConfig) {
	redeemed := metav1.NewTime(enrolledAt)
	sw := leaf()
	sw.Spec = api.SwitchSpec{MacAddress: "aa:bb:cc:00:00:01", SerialNumber: "S1", ConfigDelivery: api.ConfigDeliverySwitchlet, ProvisioningGeneration: 2,
		ZTP: &api.ZTP{SourceAddress: "192.0.2.10"}}
	sw.Status.EnrolledProvisioningGeneration = 2
	sw.Status.Enrollment = &api.SwitchEnrollmentStatus{ProvisioningGeneration: 2, RedeemedAt: &redeemed}
	sw.Status.Conditions = []metav1.Condition{{Type: api.SwitchConditionSwitchletConnected, Status: metav1.ConditionTrue, Reason: "LeaseRenewed"}}
	sc := &api.SwitchConfig{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "leaf", UID: "uid-sc", Generation: 3, CreationTimestamp: metav1.NewTime(enrolledAt.Add(5 * time.Minute)),
		OwnerReferences: []metav1.OwnerReference{{APIVersion: api.GroupVersion.String(), Kind: "Switch", Name: "leaf", UID: "uid-leaf", Controller: ptr(true)}}},
		Spec: api.SwitchConfigSpec{SchemaVersion: 1}}
	sc.Status.AppliedGeneration = 3
	sc.Status.Driver = &api.SwitchConfigDriverStatus{Name: "sonic-community"}
	sc.Status.Conditions = []metav1.Condition{{Type: api.SwitchConfigConditionConfigured, Status: metav1.ConditionTrue, Reason: "Applied", ObservedGeneration: 3}}
	return sw, sc
}

func network(name string) api.NetworkResourceSpec {
	return api.NetworkResourceSpec{SwitchRef: api.NetworkSwitchReference{Name: name}, ManagementPolicy: api.NetworkManagementPolicyManage}
}

func heldVRF(name, switchName string) *api.SwitchVRF {
	return &api.SwitchVRF{ObjectMeta: metav1.ObjectMeta{Name: name, Finalizers: []string{foreignFinalizer, networkRecoveryFinalizer},
		Annotations: map[string]string{networkRequestAnnotation: `{"switchRef":{"name":"` + switchName + `"},"name":"Vrf-a"}`, "example.com/note": "x"}},
		Spec: api.SwitchVRFSpec{NetworkResourceSpec: network(switchName), Name: "Vrf-a"}}
}

func finalizers(t *testing.T, c client.Client, obj client.Object) []string {
	t.Helper()
	if err := c.Get(t.Context(), client.ObjectKeyFromObject(obj), obj); err != nil {
		t.Fatal(err)
	}
	return obj.GetFinalizers()
}

// Every kind of the API that names a switch is looked at. A kind the
// switchlet does not know is a blocker, so a new one cannot be forgotten.
func TestDeviceKinds(t *testing.T) {
	kinds := deviceKinds(fakeClient(t).Scheme())
	for _, k := range []string{"SwitchInterface", "SwitchVLAN", "SwitchPortBreakout", "SwitchFRRMigration", "SwitchMLAG", "SwitchVRF", "SwitchBGPPeer", "SwitchEVPNPeer"} {
		if !slices.Contains(kinds, k) {
			t.Errorf("%s is missing in %v", k, kinds)
		}
	}
	for _, k := range kinds {
		d := &deviceObject{kind: k}
		special := slices.Contains([]string{"SwitchPortBreakout", "SwitchFRRMigration"}, k)
		if switchlet.SupportedKind(d.networkKind()) == special {
			t.Errorf("%s: the switchlet's name of the kind, %q, is wrong, or its support changed", k, d.networkKind())
		}
	}
}

// The cleanup removes exactly the two finalizers and the recorded request,
// only from the objects of the named switch, and only with --yes.
func TestReleaseFinalizers(t *testing.T) {
	sw, sc := movedSwitch()
	mine, other := heldVRF("a", "leaf"), heldVRF("b", "spine")
	c := fakeClient(t, sw, sc, mine, other)
	out, err := plugin(t.Context(), c, enrolledAt, false, "reprovision", "finalizers", "leaf")
	if err == nil || !strings.Contains(err.Error(), "--yes") || !strings.Contains(out, "SwitchVRF a: remove "+networkRecoveryFinalizer) || strings.Contains(out, "SwitchVRF b") {
		t.Fatalf("plan: %q %v", out, err)
	}
	if f := finalizers(t, c, mine); len(f) != 2 {
		t.Fatalf("changed without --yes: %v", f)
	}
	if out, err = plugin(t.Context(), c, enrolledAt, false, "reprovision", "finalizers", "leaf", "--yes"); err != nil {
		t.Fatalf("%q %v", out, err)
	}
	if f := finalizers(t, c, mine); !slices.Equal(f, []string{foreignFinalizer}) {
		t.Fatalf("finalizers left: %v", f)
	}
	if a := mine.Annotations; a[networkRequestAnnotation] != "" || a["example.com/note"] != "x" {
		t.Fatalf("annotations: %v", a)
	}
	if f := finalizers(t, c, other); len(f) != 2 || other.Annotations[networkRequestAnnotation] == "" {
		t.Fatalf("another switch's object was changed: %v", f)
	}
	if out, err = plugin(t.Context(), c, enrolledAt, false, "reprovision", "finalizers", "leaf", "--yes"); err != nil || !strings.Contains(out, "No object") {
		t.Fatalf("second run: %q %v", out, err)
	}
}

// Without each part of the evidence nothing is changed, and the refusal
// names what is missing.
func TestReleaseFinalizersRefusals(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*api.Switch, *api.SwitchConfig)
		want   string
	}{
		"push delivery":   {func(sw *api.Switch, _ *api.SwitchConfig) { sw.Spec.ConfigDelivery = api.ConfigDeliveryPush }, "not Switchlet"},
		"no generation":   {func(sw *api.Switch, _ *api.SwitchConfig) { sw.Spec.ProvisioningGeneration = 0 }, "provisioningGeneration of the Switch is not set"},
		"not reinstalled": {func(sw *api.Switch, _ *api.SwitchConfig) { sw.Spec.ProvisioningGeneration = 3 }, "enrolled for provisioning generation 2"},
		"grant pending": {func(sw *api.Switch, _ *api.SwitchConfig) {
			sw.Status.PendingEnrollmentGrant = &api.PendingEnrollmentGrant{}
		}, "not finished"},
		"no enrollment":         {func(sw *api.Switch, _ *api.SwitchConfig) { sw.Status.Enrollment = nil }, "redeemedAt"},
		"enrollment of another": {func(sw *api.Switch, _ *api.SwitchConfig) { sw.Status.Enrollment.ProvisioningGeneration = 1 }, "redeemedAt"},
		"not connected":         {func(sw *api.Switch, _ *api.SwitchConfig) { sw.Status.Conditions = nil }, "SwitchletConnected"},
		"foreign SwitchConfig":  {func(_ *api.Switch, sc *api.SwitchConfig) { sc.OwnerReferences[0].UID = "other" }, "another Switch object"},
		"SwitchConfig of push": {func(_ *api.Switch, sc *api.SwitchConfig) {
			sc.CreationTimestamp = metav1.NewTime(enrolledAt.Add(-time.Hour))
		}, "kubectl delete switchconfig"},
		"created with the enrollment": {func(_ *api.Switch, sc *api.SwitchConfig) {
			sc.CreationTimestamp = metav1.NewTime(enrolledAt.Add(30 * time.Second))
		}, "kubectl delete switchconfig"},
		"push status":   {func(_ *api.Switch, sc *api.SwitchConfig) { sc.Status.OwnershipAcceptedGeneration = 3 }, "push delivery wrote"},
		"no driver":     {func(_ *api.Switch, sc *api.SwitchConfig) { sc.Status.Driver = nil }, "has not reported"},
		"no conditions": {func(_ *api.Switch, sc *api.SwitchConfig) { sc.Status.Conditions = nil }, "has not reported"},
		"push state on the switch": {func(_ *api.Switch, sc *api.SwitchConfig) {
			sc.Status.AppliedGeneration = 0
			sc.Status.Conditions[0].Status, sc.Status.Conditions[0].Reason = metav1.ConditionFalse, "PushDeliveryState"
		}, "PushDeliveryState"},
		"newer generation": {func(_ *api.Switch, sc *api.SwitchConfig) { sc.Generation = 4 }, "has not applied generation 4"},
	} {
		t.Run(name, func(t *testing.T) {
			sw, sc := movedSwitch()
			tc.change(sw, sc)
			vrf := heldVRF("a", "leaf")
			c := fakeClient(t, sw, sc, vrf)
			_, err := plugin(t.Context(), c, enrolledAt, false, "reprovision", "finalizers", "leaf", "--yes", "--journals-checked")
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "nothing was changed") {
				t.Fatalf("%v", err)
			}
			if f := finalizers(t, c, vrf); len(f) != 2 {
				t.Fatalf("changed: %v", f)
			}
		})
	}
	t.Run("no SwitchConfig", func(t *testing.T) {
		sw, _ := movedSwitch()
		vrf := heldVRF("a", "leaf")
		c := fakeClient(t, sw, vrf)
		if _, err := plugin(t.Context(), c, enrolledAt, false, "reprovision", "finalizers", "leaf", "--yes"); err == nil || !strings.Contains(err.Error(), "there is no SwitchConfig") {
			t.Fatalf("%v", err)
		}
	})
	t.Run("request to another switch", func(t *testing.T) {
		sw, sc := movedSwitch()
		vrf := heldVRF("a", "leaf")
		vrf.Annotations[networkRequestAnnotation] = `{"switchRef":{"name":"spine"}}`
		c := fakeClient(t, sw, sc, vrf)
		if _, err := plugin(t.Context(), c, enrolledAt, false, "reprovision", "finalizers", "leaf", "--yes"); err == nil || !strings.Contains(err.Error(), "switch spine") {
			t.Fatalf("%v", err)
		}
		if f := finalizers(t, c, vrf); len(f) != 2 {
			t.Fatalf("changed: %v", f)
		}
	})
}

// The switchlet does not look at the journals of VLAN authority and of kinds
// it does not apply: nothing is changed, for any object, until the operator
// confirms them.
func TestReleaseFinalizersNeedsJournals(t *testing.T) {
	sw, sc := movedSwitch()
	vrf := heldVRF("a", "leaf")
	vlan := &api.SwitchVLAN{ObjectMeta: metav1.ObjectMeta{Name: "v10", Finalizers: []string{vlanAuthorityFinalizer, "sonic.k8c.io/intent-vlan"}},
		Spec: api.SwitchVLANSpec{SwitchRef: api.SwitchVLANReference{Name: "leaf"}, VLANID: 10, ReconcilePolicy: api.VLANReconcilePolicyAuthoritative}}
	frr := &api.SwitchFRRMigration{ObjectMeta: metav1.ObjectMeta{Name: "frr", Finalizers: []string{networkRecoveryFinalizer}}, Spec: api.SwitchFRRMigrationSpec{NetworkResourceSpec: network("leaf")}}
	c := fakeClient(t, sw, sc, vrf, vlan, frr)
	_, err := plugin(t.Context(), c, enrolledAt, false, "reprovision", "finalizers", "leaf", "--yes")
	if err == nil || !strings.Contains(err.Error(), "--journals-checked") || !strings.Contains(err.Error(), "vlan-*.json") || !strings.Contains(err.Error(), "kind FRRMigration") {
		t.Fatalf("%v", err)
	}
	if f := finalizers(t, c, vrf); len(f) != 2 {
		t.Fatalf("changed: %v", f)
	}
	out, err := plugin(t.Context(), c, enrolledAt, false, "reprovision", "finalizers", "leaf", "--yes", "--journals-checked")
	if err != nil || !strings.Contains(out, "create an Owned SwitchVLAN for VLAN 10") {
		t.Fatalf("%q %v", out, err)
	}
	if f := finalizers(t, c, vlan); !slices.Equal(f, []string{"sonic.k8c.io/intent-vlan"}) {
		t.Fatalf("VLAN: %v", f)
	}
	if f := finalizers(t, c, frr); len(f) != 0 {
		t.Fatalf("FRR migration: %v", f)
	}
}

// An object that changed after it was read is not patched.
func TestReleaseFinalizersConflict(t *testing.T) {
	sw, sc := movedSwitch()
	vrf := heldVRF("a", "leaf")
	c := interceptor.NewClient(fakeClient(t, sw, sc, vrf).(client.WithWatch), interceptor.Funcs{
		Patch: func(ctx context.Context, w client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			current := &api.SwitchVRF{}
			if err := w.Get(ctx, client.ObjectKeyFromObject(obj), current); err != nil {
				return err
			}
			current.Labels = map[string]string{"changed": "meanwhile"}
			if err := w.Update(ctx, current); err != nil {
				return err
			}
			return w.Patch(ctx, obj, patch, opts...)
		},
	})
	if _, err := plugin(t.Context(), c, enrolledAt, false, "reprovision", "finalizers", "leaf", "--yes"); err == nil || !strings.Contains(err.Error(), "0 of 1 objects were changed") {
		t.Fatalf("%v", err)
	}
	if f := finalizers(t, c, vrf); len(f) != 2 {
		t.Fatalf("changed: %v", f)
	}
}

func TestCheckReprovision(t *testing.T) {
	sw, sc := movedSwitch()
	sw.Spec.ConfigDelivery, sw.Spec.ProvisioningGeneration = api.ConfigDeliveryPush, 0
	c := fakeClient(t, sw, sc)
	if out, err := plugin(t.Context(), c, enrolledAt, false, "reprovision", "check", "leaf"); err != nil || !strings.Contains(out, "Blockers: 0") || !strings.Contains(out, "config_db.json") {
		t.Fatalf("a switch without a blocker: %q %v", out, err)
	}

	sw, sc = movedSwitch()
	sw.Spec.SerialNumber = ""
	sw.Spec.NextBootMode = api.NextBootModeInstallOS
	sw.Spec.Containers = []api.Container{{Name: "sonic-agent"}}
	sc.Spec.BGP = []api.SwitchConfigBGP{{LocalASN: 65001, RouterID: "192.0.2.1"}}
	sc.Spec.BGPPeers = []api.SwitchConfigBGPPeer{
		{Address: "192.0.2.2", RemoteASN: 65002, AdminState: api.AdminStateUp, PasswordSecretKey: "peer"},
		{Address: "192.0.2.3", RemoteASN: 65002, AdminState: api.AdminStateDown}}
	sc.Spec.EVPNPeers = []api.SwitchConfigEVPNPeer{{Address: "192.0.2.4", AdminState: api.AdminStateUp}}
	vlan := func(name string, id uint32, p api.VLANReconcilePolicy) *api.SwitchVLAN {
		return &api.SwitchVLAN{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: api.SwitchVLANSpec{SwitchRef: api.SwitchVLANReference{Name: "leaf"}, VLANID: id, ReconcilePolicy: p, ManagementPolicy: api.VLANManagementPolicyManage}}
	}
	leftOut := &api.SwitchVRF{ObjectMeta: metav1.ObjectMeta{Name: "left-out"}, Spec: api.SwitchVRFSpec{NetworkResourceSpec: network("leaf"), Name: "Vrf-b"}}
	leftOut.Status.Conditions = []metav1.Condition{{Type: compiledCondition, Status: metav1.ConditionFalse, Reason: "ConflictingClaim", Message: "taken"}}
	observed := &api.SwitchVRF{ObjectMeta: metav1.ObjectMeta{Name: "observed"}, Spec: api.SwitchVRFSpec{NetworkResourceSpec: network("leaf"), Name: "Vrf-c"}}
	observed.Spec.ManagementPolicy = api.NetworkManagementPolicyObserve
	breakout := func(name, sw string) *api.SwitchPortBreakout {
		return &api.SwitchPortBreakout{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: api.SwitchPortBreakoutSpec{SwitchRef: api.SwitchPortBreakoutReference{Name: sw}, Port: "Ethernet0", ManagementPolicy: "Manage"}}
	}
	c = fakeClient(t, sw, sc, vlan("v10", 10, api.VLANReconcilePolicyAuthoritative), vlan("v20", 20, api.VLANReconcilePolicyOwned), leftOut, observed, heldVRF("held", "leaf"),
		breakout("mine", "leaf"), breakout("others", "spine"),
		&api.SwitchFRRMigration{ObjectMeta: metav1.ObjectMeta{Name: "frr"}, Spec: api.SwitchFRRMigrationSpec{NetworkResourceSpec: network("leaf")}},
		&api.SwitchMLAG{ObjectMeta: metav1.ObjectMeta{Name: "mlag"}, Spec: api.SwitchMLAGSpec{NetworkResourceSpec: network("leaf"), PeerSwitchRef: api.NetworkSwitchReference{Name: "spine"}}})
	out, err := plugin(t.Context(), c, enrolledAt, false, "reprovision", "check", "leaf")
	if !errors.Is(err, ErrNotReady) {
		t.Fatalf("%q %v", out, err)
	}
	blockers, warnings, _ := strings.Cut(out, "Warnings:")
	for _, want := range []string{"serialNumber", "bgpPeers[default/192.0.2.2].passwordSecretKey", "SwitchVLAN v10", "SwitchPortBreakout mine", "SwitchFRRMigration frr", "SwitchVRF left-out is not in the SwitchConfig (ConflictingClaim)"} {
		if !strings.Contains(blockers, want) {
			t.Errorf("no blocker %q in %s", want, blockers)
		}
	}
	for _, want := range []string{"BGP peer 192.0.2.2 (VRF default) is Up", "EVPN peer 192.0.2.4 is Up", "SwitchMLAG mlag: the MLAG of the pair with spine is down", "InstallOS", "container sonic-agent", "baseConfiguration.frrMode", "1 objects are only observed", "1 objects carry a finalizer"} {
		if !strings.Contains(warnings, want) {
			t.Errorf("no warning %q in %s", want, warnings)
		}
	}
	for _, not := range []string{"192.0.2.3", "others", "SwitchVLAN v20"} {
		if strings.Contains(out, not) {
			t.Errorf("%q in %s", not, out)
		}
	}

	// Without a SwitchConfig nothing can be checked.
	sw, _ = movedSwitch()
	if out, err := plugin(t.Context(), fakeClient(t, sw), enrolledAt, false, "reprovision", "check", "leaf"); !errors.Is(err, ErrNotReady) || !strings.Contains(out, "there is no SwitchConfig") {
		t.Fatalf("%q %v", out, err)
	}
}

// A kind whose CRD is not installed has no objects; any other failure to
// list is an error, never "nothing found".
func TestDeviceObjectsListErrors(t *testing.T) {
	sw, sc := movedSwitch()
	list := func(err error) client.Client {
		return interceptor.NewClient(fakeClient(t, sw, sc).(client.WithWatch), interceptor.Funcs{
			List: func(ctx context.Context, w client.WithWatch, l client.ObjectList, opts ...client.ListOption) error {
				if _, ok := l.(*api.SwitchVLANList); ok {
					return err
				}
				return w.List(ctx, l, opts...)
			},
		})
	}
	if _, err := deviceObjects(t.Context(), list(&meta.NoKindMatchError{}), "leaf"); err != nil {
		t.Fatal(err)
	}
	if _, err := deviceObjects(t.Context(), list(errors.New("forbidden")), "leaf"); err == nil || !strings.Contains(err.Error(), "listing SwitchVLAN objects") {
		t.Fatalf("%v", err)
	}
}

// The check moves the layout of a SwitchPortBreakout into the base
// configuration and names one that differs.
func TestReprovisionCheckBreakouts(t *testing.T) {
	for name, tc := range map[string]struct {
		policy             api.BreakoutManagementPolicy
		base, status, want string
		blocker            bool
	}{
		"missing":           {"Manage", "", "4x25G", "Add {port: Ethernet0, mode: 4x25G} to spec.baseConfiguration.breakouts of the Switch", true},
		"moved":             {"Manage", "4x25G", "4x25G", "sets Ethernet0 to 4x25G already. Delete the object", true},
		"mismatch":          {"Manage", "2x50G", "", "sets Ethernet0 to mode 4x25G, but spec.baseConfiguration.breakouts of the Switch sets it to 2x50G", true},
		"not on the switch": {"Manage", "4x25G", "1x100G", "Ethernet0 is in mode 1x100G on the switch, not in mode 4x25G", true},
		"observed":          {"Observe", "", "2x50G", "Add {port: Ethernet0, mode: 2x50G}", false},
		"observed mismatch": {"Observe", "4x25G", "2x50G", "observes Ethernet0 in mode 2x50G, but spec.baseConfiguration.breakouts of the Switch sets 4x25G", false},
		"observed moved":    {"Observe", "4x25G", "4x25G", "1 objects are only observed", false},
	} {
		t.Run(name, func(t *testing.T) {
			sw, sc := movedSwitch()
			if tc.base != "" {
				sw.Spec.BaseConfiguration = &api.BaseConfiguration{Breakouts: []api.BaseBreakout{{Port: "Ethernet4", Mode: "1x40G"}, {Port: "Ethernet0", Mode: tc.base}}}
			}
			b := &api.SwitchPortBreakout{ObjectMeta: metav1.ObjectMeta{Name: "b"}, Spec: api.SwitchPortBreakoutSpec{
				SwitchRef: api.SwitchPortBreakoutReference{Name: "leaf"}, Port: "Ethernet0", Mode: "4x25G", ManagementPolicy: tc.policy}}
			b.Status.Mode = tc.status
			out, err := plugin(t.Context(), fakeClient(t, sw, sc, b), enrolledAt, false, "reprovision", "check", "leaf")
			if !strings.Contains(out, tc.want) || errors.Is(err, ErrNotReady) != tc.blocker {
				t.Fatalf("no %q: %v\n%s", tc.want, err, out)
			}
			if name == "observed moved" && strings.Contains(out, "SwitchPortBreakout b") {
				t.Errorf("a layout that is moved is reported:\n%s", out)
			}
		})
	}
}
