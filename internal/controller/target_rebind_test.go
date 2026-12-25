// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

const (
	rebindMAC      = "aa:bb:cc:dd:ee:ff"
	rebindOtherMAC = "aa:bb:cc:dd:ee:00"
)

// rebindFamily is one of the three binding families, with an object that was
// bound while spec.macAddress was empty.
type rebindFamily struct {
	c          client.Client
	obj        client.Object
	sw         *api.Switch
	annotation string
	reconcile  func() error
	// writes counts every state-changing call to the agent.
	writes func() int
	// device sets the answer of GetDeviceInfo.
	device func(func() (*agent.SwitchDevice, error))
	// refused is the condition reason of a refused binding.
	refused string
	// conditions and targetIdentity (nil for the network kinds) read obj.
	conditions     func() []metav1.Condition
	targetIdentity func() string
}

func (f *rebindFamily) get(t *testing.T) {
	t.Helper()
	if err := f.c.Get(t.Context(), client.ObjectKeyFromObject(f.obj), f.obj); err != nil {
		t.Fatal(err)
	}
}

func (f *rebindFamily) setSwitch(t *testing.T, change func(*api.Switch)) {
	t.Helper()
	if err := f.c.Get(t.Context(), client.ObjectKeyFromObject(f.sw), f.sw); err != nil {
		t.Fatal(err)
	}
	change(f.sw)
	if err := f.c.Update(t.Context(), f.sw); err != nil {
		t.Fatal(err)
	}
}

func (f *rebindFamily) reports(mac string) {
	f.device(func() (*agent.SwitchDevice, error) { return &agent.SwitchDevice{LocalMacAddress: mac}, nil })
}

func rebindNetworkFamily(kind, spec string, onSwitch bool) func(*testing.T) *rebindFamily {
	return func(t *testing.T) *rebindFamily {
		obj, sw, a, c, r := networkFixture(t, kind, spec)
		f := &rebindFamily{c: c, obj: obj, sw: sw, annotation: networkTargetAnnotation, refused: "RecoveryBlocked"}
		var stage *networkStage
		staged := 0
		if onSwitch {
			// The SwitchConfig delivery with --switchconfig-recovery-on-switch:
			// neither a recorded request nor a finalizer.
			f.refused = "TargetChanged"
			r.DeliverThroughSwitchConfig, r.RecoveryOnSwitch = true, true
			stage = &networkStage{bind: true, run: func(client.Object, *api.Switch, string, *agent.NetworkRequest, func() error) (string, string) {
				staged++
				return networkReasonSwitchConfigStaged, "staged"
			}}
		}
		f.reconcile = func() error {
			_, err := r.reconcileNetwork(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(obj)}, stage, nil)
			return err
		}
		f.writes = func() int { return len(a.requests) + len(a.recoveries) + staged }
		f.device = func(d func() (*agent.SwitchDevice, error)) { a.device = d }
		f.conditions = func() []metav1.Condition { _, status, _ := networkFields(obj); return status.Conditions }
		return f
	}
}

func rebindBreakoutFamily(t *testing.T) *rebindFamily {
	b, sw, a, c, r := breakoutFixture(t)
	return &rebindFamily{c: c, obj: b, sw: sw, annotation: breakoutTargetAnnotation, refused: "BreakoutBlocked",
		reconcile:      func() error { return reconcileBreakout(t, r, b) },
		writes:         func() int { return len(a.requests) },
		device:         func(d func() (*agent.SwitchDevice, error)) { a.device = d },
		conditions:     func() []metav1.Condition { return b.Status.Conditions },
		targetIdentity: func() string { return b.Status.TargetIdentity },
	}
}

func rebindVLANFamily(t *testing.T) *rebindFamily {
	v, sw, a, c, r := authorityFixture(t)
	return &rebindFamily{c: c, obj: v, sw: sw, annotation: vlanAuthorityTargetAnnotation, refused: "AuthorityBlocked",
		reconcile:      func() error { return authorityReconcile(t, r, v) },
		writes:         func() int { return len(a.requests) + len(a.releases) },
		device:         func(d func() (*agent.SwitchDevice, error)) { a.device = d },
		conditions:     func() []metav1.Condition { return v.Status.Conditions },
		targetIdentity: func() string { return v.Status.TargetIdentity },
	}
}

func rebindFamilies() map[string]func(*testing.T) *rebindFamily {
	families := map[string]func(*testing.T) *rebindFamily{
		"breakout":       rebindBreakoutFamily,
		"VLAN authority": rebindVLANFamily,
		"VRF on switch":  rebindNetworkFamily("VRF", `{"name":"VrfBlue"}`, true),
	}
	for _, s := range networkTestSpecs {
		families[s.kind] = rebindNetworkFamily(s.kind, s.spec, false)
	}
	return families
}

// bind runs the first reconcile, which only persists the binding.
func (f *rebindFamily) bind(t *testing.T) string {
	t.Helper()
	if err := f.reconcile(); err != nil {
		t.Fatal(err)
	}
	f.get(t)
	bound := f.obj.GetAnnotations()[f.annotation]
	if bound == "" || f.writes() != 0 {
		t.Fatalf("setup: binding %q, writes %d", bound, f.writes())
	}
	return bound
}

func TestTargetRebindFilledInMAC(t *testing.T) {
	t.Parallel()
	for name, family := range rebindFamilies() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := family(t)
			bound := f.bind(t)
			before := maps.Clone(f.obj.GetAnnotations())
			finalizers := slices.Clone(f.obj.GetFinalizers())
			f.setSwitch(t, func(s *api.Switch) { s.Spec.MacAddress = rebindMAC })
			f.reports(strings.ToUpper(rebindMAC))
			if err := f.reconcile(); err != nil {
				t.Fatalf("the agent reports the MAC address that was filled in: %v", err)
			}
			f.get(t)
			rebound := f.obj.GetAnnotations()[f.annotation]
			if rebound == bound || rebound == "" {
				t.Fatalf("not bound again: %q", rebound)
			}
			if f.writes() != 0 {
				t.Fatal("written to the switch in the reconcile that bound the object again")
			}
			before[f.annotation] = rebound
			if !maps.Equal(before, f.obj.GetAnnotations()) || !slices.Equal(finalizers, f.obj.GetFinalizers()) {
				t.Fatalf("recorded work changed: %v %v", f.obj.GetAnnotations(), f.obj.GetFinalizers())
			}
			if f.targetIdentity != nil && f.targetIdentity() != rebound {
				t.Fatalf("status.targetIdentity %q, annotation %q", f.targetIdentity(), rebound)
			}
			if c := meta.FindStatusCondition(f.conditions(), "Ready"); c == nil || c.Reason != reasonTargetBound || c.Status == metav1.ConditionTrue {
				t.Fatalf("Ready: %+v", c)
			}
			for range 2 {
				if err := f.reconcile(); err != nil {
					t.Fatalf("does not proceed: %v", err)
				}
			}
			if f.writes() == 0 {
				t.Fatal("the object does not proceed after it was bound again")
			}
			f.get(t)
			if f.obj.GetAnnotations()[f.annotation] != rebound {
				t.Fatal("binding changed again")
			}
		})
	}
}

func TestTargetRebindRefusals(t *testing.T) {
	t.Parallel()
	const notConfirmed, changed = "after the object was bound", "is a hash of the object's UID"
	fill := func(s *api.Switch) { s.Spec.MacAddress = rebindMAC }
	for _, tc := range []struct {
		name string
		// boundMAC is spec.macAddress when the object was bound.
		boundMAC string
		change   func(*api.Switch)
		device   func() (*agent.SwitchDevice, error)
		want     []string
	}{
		{name: "agent reports another MAC", change: fill, want: []string{notConfirmed, "the agent reports MAC address " + rebindOtherMAC},
			device: func() (*agent.SwitchDevice, error) {
				return &agent.SwitchDevice{LocalMacAddress: rebindOtherMAC}, nil
			}},
		{name: "agent unreachable", change: fill, want: []string{notConfirmed, "did not answer", "offline"},
			device: func() (*agent.SwitchDevice, error) { return nil, errors.New("offline") }},
		{name: "agent reports no MAC", change: fill, want: []string{notConfirmed, "reports no MAC address"},
			device: func() (*agent.SwitchDevice, error) { return &agent.SwitchDevice{}, nil }},
		{name: "cached status MAC", want: []string{notConfirmed, "offline"},
			change: func(s *api.Switch) { fill(s); s.Status.MACAddress = rebindMAC },
			device: func() (*agent.SwitchDevice, error) { return nil, errors.New("offline") }},
		{name: "changed MAC", boundMAC: rebindOtherMAC, change: fill, want: []string{changed}},
		{name: "emptied MAC", boundMAC: rebindMAC, change: func(s *api.Switch) { s.Spec.MacAddress = "" }, want: []string{changed}},
		{name: "changed Switch UID", change: func(s *api.Switch) { fill(s); s.UID = "replacement" }, want: []string{changed}},
		{name: "changed endpoint", change: func(s *api.Switch) { fill(s); s.Spec.Management.Host = "192.0.2.20" }, want: []string{changed}},
		{name: "changed credentials", change: func(s *api.Switch) {
			fill(s)
			s.Spec.Management.Credentials = corev1.ObjectReference{Name: "other"}
		}, want: []string{changed}},
	} {
		for name, family := range rebindFamilies() {
			t.Run(tc.name+"/"+name, func(t *testing.T) {
				t.Parallel()
				f := family(t)
				f.setSwitch(t, func(s *api.Switch) { s.Spec.MacAddress = tc.boundMAC })
				bound := f.bind(t)
				f.setSwitch(t, tc.change)
				if tc.device != nil {
					f.device(tc.device)
				} else {
					// Its answer must not matter.
					f.reports(rebindMAC)
				}
				for range 3 {
					err := f.reconcile()
					if err == nil {
						t.Fatal("not refused")
					}
					for _, want := range tc.want {
						if !strings.Contains(err.Error(), want) {
							t.Fatalf("message does not contain %q: %v", want, err)
						}
					}
				}
				f.get(t)
				if f.obj.GetAnnotations()[f.annotation] != bound || f.writes() != 0 {
					t.Fatalf("refused, but binding changed or %d writes", f.writes())
				}
				if f.targetIdentity != nil && f.targetIdentity() != bound {
					t.Fatalf("status.targetIdentity changed: %q", f.targetIdentity())
				}
				if c := meta.FindStatusCondition(f.conditions(), "Ready"); c == nil || c.Reason != f.refused || c.Status == metav1.ConditionTrue {
					t.Fatalf("Ready: %+v", c)
				}
			})
		}
	}
}

// The Switch or the object changes while the agent is asked: nothing is bound.
func TestTargetRebindIsCompareAndSwap(t *testing.T) {
	t.Parallel()
	for name, family := range rebindFamilies() {
		for _, changed := range []string{"switch", "object"} {
			t.Run(changed+"/"+name, func(t *testing.T) {
				t.Parallel()
				f := family(t)
				bound := f.bind(t)
				f.setSwitch(t, func(s *api.Switch) { s.Spec.MacAddress = rebindMAC })
				f.device(func() (*agent.SwitchDevice, error) {
					if changed == "switch" {
						f.setSwitch(t, func(s *api.Switch) { s.Spec.MacAddress = rebindOtherMAC })
					} else {
						f.get(t)
						f.obj.SetLabels(map[string]string{"edited": "true"})
						if err := f.c.Update(t.Context(), f.obj); err != nil {
							t.Fatal(err)
						}
					}
					return &agent.SwitchDevice{LocalMacAddress: rebindMAC}, nil
				})
				if err := f.reconcile(); err == nil {
					t.Fatal("bound against a concurrent change")
				}
				f.get(t)
				if f.obj.GetAnnotations()[f.annotation] != bound || f.writes() != 0 {
					t.Fatal("binding changed or written")
				}
			})
		}
	}
}

// The manager never dials a switchlet, so the MAC address cannot be confirmed.
func TestTargetRebindSwitchlet(t *testing.T) {
	enableSwitchletDelivery(t, true)
	for name, family := range map[string]func(*testing.T) *rebindFamily{
		"network": rebindNetworkFamily("VRF", `{"name":"VrfBlue"}`, true), "breakout": rebindBreakoutFamily,
	} {
		t.Run(name, func(t *testing.T) {
			f := family(t)
			bound := f.bind(t)
			f.setSwitch(t, func(s *api.Switch) {
				s.Spec.MacAddress, s.Spec.ConfigDelivery = rebindMAC, api.ConfigDeliverySwitchlet
			})
			f.device(func() (*agent.SwitchDevice, error) {
				t.Error("dialed a switchlet")
				return nil, errors.New("dialed")
			})
			if err := f.reconcile(); err == nil || !strings.Contains(err.Error(), "Set spec.configDelivery of Switch leaf to Push") {
				t.Fatalf("err %v", err)
			}
			f.get(t)
			if f.obj.GetAnnotations()[f.annotation] != bound {
				t.Fatal("bound without evidence")
			}
		})
	}
}

// A recorded operation survives the rebind: it is recovered with the request
// recorded under the old binding, also for a deleted object, and a failed
// recovery keeps the finalizer.
func TestTargetRebindPendingNetworkRecovery(t *testing.T) {
	t.Parallel()
	for _, deleted := range []bool{false, true} {
		for _, resource := range networkTestSpecs {
			name := resource.kind
			if deleted {
				name += " deleted"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				obj, sw, a, c, r := networkFixture(t, resource.kind, resource.spec)
				req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(obj)}
				if _, err := r.Reconcile(t.Context(), req); err != nil {
					t.Fatal(err)
				}
				a.writeErr = errors.New("outcome unknown")
				if _, err := r.Reconcile(t.Context(), req); err == nil {
					t.Fatal("setup: the write must end with an unknown outcome")
				}
				sw.Spec.MacAddress = rebindMAC
				if err := c.Update(t.Context(), sw); err != nil {
					t.Fatal(err)
				}
				get := func() {
					if err := c.Get(t.Context(), req.NamespacedName, obj); err != nil {
						t.Fatal(err)
					}
				}
				get()
				recorded := obj.GetAnnotations()[networkRequestAnnotation]
				if deleted {
					if err := c.Delete(t.Context(), obj); err != nil {
						t.Fatal(err)
					}
				}
				recoveries, writes := len(a.recoveries), len(a.requests)
				a.recoverErr = errors.New("journal conflict")
				if result, err := r.Reconcile(t.Context(), req); err != nil || result.RequeueAfter == 0 {
					t.Fatalf("rebind: %+v %v", result, err)
				}
				get()
				if len(a.recoveries) != recoveries || obj.GetAnnotations()[networkRequestAnnotation] != recorded || !controllerutil.ContainsFinalizer(obj, networkRecoveryFinalizer) {
					t.Fatal("the rebind recovered, or dropped the recorded operation")
				}
				if _, err := r.Reconcile(t.Context(), req); err == nil || !strings.Contains(err.Error(), "journal conflict") {
					t.Fatalf("recovery error not reported: %v", err)
				}
				get()
				if len(a.recoveries) != recoveries+1 || string(a.recoveries[recoveries].Spec) != recorded || !controllerutil.ContainsFinalizer(obj, networkRecoveryFinalizer) {
					t.Fatalf("recovery must run with the recorded request and keep the finalizer on failure: %+v", a.recoveries)
				}
				if len(a.requests) != writes {
					t.Fatal("written before the recovery completed")
				}
				a.recoverErr, a.writeErr = nil, nil
				if _, err := r.Reconcile(t.Context(), req); err != nil {
					t.Fatal(err)
				}
				if deleted {
					if err := c.Get(t.Context(), req.NamespacedName, obj); !apierrors.IsNotFound(err) {
						t.Fatalf("deletion must complete after the recovery: %v", err)
					}
				} else if len(a.requests) != writes+1 {
					t.Fatal("does not proceed after the recovery")
				}
			})
		}
	}
}

// An unfinished breakout keeps status.pending and the recorded prior children
// through the rebind; the agent's journal then decides about the same request.
func TestTargetRebindPendingBreakout(t *testing.T) {
	t.Parallel()
	b, sw, a, c, r := breakoutFixture(t)
	if err := reconcileBreakout(t, r, b); err != nil {
		t.Fatal(err)
	}
	a.writeErr = errors.New("save outcome unknown")
	if err := reconcileBreakout(t, r, b); err == nil {
		t.Fatal("setup: the write must end with an unknown outcome")
	}
	before := getBreakout(t, c, b)
	if !before.Status.Pending || len(before.Status.PreviousChildren) == 0 {
		t.Fatalf("setup: %+v", before.Status)
	}
	sw.Spec.MacAddress = rebindMAC
	if err := c.Update(t.Context(), sw); err != nil {
		t.Fatal(err)
	}
	a.device = func() (*agent.SwitchDevice, error) { return &agent.SwitchDevice{LocalMacAddress: rebindMAC}, nil }
	if err := reconcileBreakout(t, r, b); err != nil {
		t.Fatal(err)
	}
	got := getBreakout(t, c, b)
	if !got.Status.Pending || !slices.Equal(got.Status.PreviousChildren, before.Status.PreviousChildren) || len(a.requests) != 1 {
		t.Fatalf("recorded operation changed: %+v", got.Status)
	}
	a.writeErr = nil
	if err := reconcileBreakout(t, r, b); err != nil {
		t.Fatal(err)
	}
	if len(a.requests) != 2 || a.requests[0] != a.requests[1] || !meta.IsStatusConditionTrue(getBreakout(t, c, b).Status.Conditions, "Ready") {
		t.Fatalf("does not finish the operation: %+v", a.requests)
	}
}

// Owned VLANs, also deleted ones with a pending save, are bound again and then
// released by the agent's rules.
func TestTargetRebindPendingVLANAuthority(t *testing.T) {
	t.Parallel()
	v, sw, a, c, r := authorityFixture(t)
	acquireAuthority(t, r, v, a)
	sw.Spec.MacAddress = rebindMAC
	if err := c.Update(t.Context(), sw); err != nil {
		t.Fatal(err)
	}
	if err := c.Delete(t.Context(), getAuthorityVLAN(t, c, v)); err != nil {
		t.Fatal(err)
	}
	a.device = func() (*agent.SwitchDevice, error) { return &agent.SwitchDevice{LocalMacAddress: rebindMAC}, nil }
	a.releaseErr = errors.New("persistence pending")
	if err := authorityReconcile(t, r, v); err != nil {
		t.Fatal(err)
	}
	got := getAuthorityVLAN(t, c, v)
	if len(got.Finalizers) != 1 || got.Status.OwnerID != string(v.UID) || len(a.releases) != 0 {
		t.Fatalf("the rebind released or dropped the ownership: %+v", got)
	}
	if err := authorityReconcile(t, r, v); err == nil || !strings.Contains(err.Error(), "persistence pending") {
		t.Fatalf("release error not reported: %v", err)
	}
	if got := getAuthorityVLAN(t, c, v); len(got.Finalizers) != 1 {
		t.Fatal("finalizer dropped with a pending save")
	}
	a.releaseErr = nil
	if err := authorityReconcile(t, r, v); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(t.Context(), client.ObjectKeyFromObject(v), &api.SwitchVLAN{}); !apierrors.IsNotFound(err) {
		t.Fatalf("deletion must complete after the release: %v", err)
	}
}

// A rebind interrupted between the annotation and the status is finished, with
// the same evidence; any other disagreement of the two is refused.
func TestTargetRebindInterrupted(t *testing.T) {
	t.Parallel()
	for name, family := range map[string]func(*testing.T) *rebindFamily{"breakout": rebindBreakoutFamily, "VLAN authority": rebindVLANFamily} {
		for _, tc := range []string{"confirmed", "unconfirmed", "status bound, annotation old"} {
			t.Run(name+"/"+tc, func(t *testing.T) {
				t.Parallel()
				f := family(t)
				old := f.bind(t)
				f.setSwitch(t, func(s *api.Switch) { s.Spec.MacAddress = rebindMAC })
				f.reports(rebindMAC)
				if err := f.reconcile(); err != nil {
					t.Fatal(err)
				}
				f.get(t)
				rebound := f.targetIdentity()
				if tc == "status bound, annotation old" {
					f.obj.GetAnnotations()[f.annotation] = old
					if err := f.c.Update(t.Context(), f.obj); err != nil {
						t.Fatal(err)
					}
				} else {
					switch o := f.obj.(type) {
					case *api.SwitchPortBreakout:
						o.Status.TargetIdentity = old
					case *api.SwitchVLAN:
						o.Status.TargetIdentity = old
					}
					if err := f.c.Status().Update(t.Context(), f.obj); err != nil {
						t.Fatal(err)
					}
				}
				if tc == "unconfirmed" {
					f.reports(rebindOtherMAC)
				}
				err := f.reconcile()
				f.get(t)
				if tc == "confirmed" {
					if err != nil || f.targetIdentity() != rebound || f.obj.GetAnnotations()[f.annotation] != rebound {
						t.Fatalf("not finished: %v", err)
					}
				} else if err == nil {
					t.Fatal("not refused")
				}
				if f.writes() != 0 {
					t.Fatal("written")
				}
			})
		}
	}
}

func TestCheckPeerBinding(t *testing.T) {
	t.Parallel()
	obj, sw, _, _, r := networkFixture(t, "VRF", `{"name":"VrfBlue"}`)
	if err := r.checkPeerBinding(obj, sw, "VRF", "x"); err != nil {
		t.Fatal(err)
	}
	obj.SetAnnotations(map[string]string{networkTargetAnnotation: networkBinding(obj, sw, "VRF", "x")})
	if err := r.checkPeerBinding(obj, sw, "VRF", "x"); err != nil {
		t.Fatal(err)
	}
	sw.Spec.MacAddress = rebindMAC
	if err := r.checkPeerBinding(obj, sw, "VRF", "x"); err == nil || !strings.Contains(err.Error(), "waiting until it is bound again") {
		t.Fatalf("err %v", err)
	}
	sw.UID = "replacement"
	if err := r.checkPeerBinding(obj, sw, "VRF", "x"); err == nil || strings.Contains(err.Error(), "waiting") {
		t.Fatalf("err %v", err)
	}
}
