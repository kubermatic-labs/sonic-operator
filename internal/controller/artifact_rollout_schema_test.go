//go:build integration

// SPDX-License-Identifier: Apache-2.0
package controller

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/yaml"
)

// The rollout against a real API server: CEL rules, defaults, generation
// bookkeeping, and a write that the API server refuses.
func TestArtifactRolloutSchemaAndAPIServer(t *testing.T) {
	env := &envtest.Environment{BinaryAssetsDirectory: getFirstFoundEnvTestBinaryDir(), ErrorIfCRDPathMissing: true, CRDDirectoryPaths: []string{filepath.Join("..", "..", "config", "crd", "bases")}}
	cfg, err := env.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Error(err)
		}
	})
	scheme := runtime.NewScheme()
	_ = api.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if err := c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: rolloutNS}}); err != nil {
		t.Fatal(err)
	}

	template := func(binary string) api.SwitchArtifactTemplateSpec {
		return api.SwitchArtifactTemplateSpec{ManagementPolicy: "Manage", Switchlet: &api.ArtifactSwitchletRelease{URL: "https://releases.example/s", SHA256: binary}}
	}
	rollout := func(name string, tmpl api.SwitchArtifactTemplateSpec) *api.SwitchArtifactRollout {
		return &api.SwitchArtifactRollout{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: rolloutNS}, Spec: api.SwitchArtifactRolloutSpec{
			Selector: metav1.LabelSelector{MatchLabels: map[string]string{"fleet": "yes"}}, Template: tmpl,
			SpineSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"role": "spine"}}}}
	}

	invalid := map[string]func(*api.SwitchArtifactRollout){
		"without a switchlet":    func(ro *api.SwitchArtifactRollout) { ro.Spec.Template.Switchlet = nil },
		"without spine selector": func(ro *api.SwitchArtifactRollout) { ro.Spec.SpineSelector = nil },
		// An empty selector matches every Switch, not none.
		"empty spine selector": func(ro *api.SwitchArtifactRollout) { ro.Spec.SpineSelector = &metav1.LabelSelector{} },
		"spine selector with empty lists": func(ro *api.SwitchArtifactRollout) {
			ro.Spec.SpineSelector = &metav1.LabelSelector{MatchLabels: map[string]string{}, MatchExpressions: []metav1.LabelSelectorRequirement{}}
		},
		"zero batch":     func(ro *api.SwitchArtifactRollout) { ro.Spec.BatchSize = -1 },
		"short deadline": func(ro *api.SwitchArtifactRollout) { ro.Spec.ProgressDeadlineSeconds = 10 },
	}
	for name, change := range invalid {
		ro := rollout("invalid", template(binA))
		change(ro)
		if err := c.Create(ctx, ro); !apierrors.IsInvalid(err) {
			t.Fatalf("%s accepted: %v", name, err)
		}
	}

	// The documented selector that matches no Switch is accepted.
	noSpines := rollout("no-spines", template(binA))
	noSpines.Spec.SpineSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"sonic.k8c.io/no-spines": "true"}}
	if err := c.Create(ctx, noSpines); err != nil {
		t.Fatal("selector that matches no Switch rejected: ", err)
	}
	_ = c.Delete(ctx, noSpines)
	byExpression := rollout("spines-by-expression", template(binA))
	byExpression.Spec.SpineSelector = &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "role", Operator: metav1.LabelSelectorOpIn, Values: []string{"spine"}}}}
	if err := c.Create(ctx, byExpression); err != nil {
		t.Fatal("spine selector by expression rejected: ", err)
	}
	_ = c.Delete(ctx, byExpression)

	sample, err := os.ReadFile(filepath.Join("..", "..", "config", "samples", "sonic_v1alpha1_switchartifactrollout.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	fromSample := &api.SwitchArtifactRollout{}
	if err := yaml.UnmarshalStrict(sample, fromSample); err != nil {
		t.Fatal(err)
	}
	fromSample.Namespace = rolloutNS
	if err := c.Create(ctx, fromSample); err != nil {
		t.Fatal("sample rejected: ", err)
	}
	_ = c.Delete(ctx, fromSample)

	ro := rollout("agents", template(binA))
	if err := c.Create(ctx, ro); err != nil {
		t.Fatal(err)
	}
	if ro.Spec.BatchSize != 1 || ro.Spec.PauseOnFailure == nil || !*ro.Spec.PauseOnFailure || ro.Spec.ProgressDeadlineSeconds != 900 {
		t.Fatalf("defaults %+v", ro.Spec)
	}
	for _, name := range []string{"sw-1", "sw-2"} {
		sw := &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{"fleet": "yes"}}}
		sw.Spec.Management.Host = "198.51.100.10"
		sw.Spec.Management.Port = "57400"
		if err := c.Create(ctx, sw); err != nil {
			t.Fatal(err)
		}
	}
	r := &ArtifactRolloutReconciler{AllowSwitchletUpgrades: true, Client: c, APIReader: c}
	step := func() *api.SwitchArtifactRollout {
		t.Helper()
		for range 3 {
			res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ro)})
			if err != nil {
				t.Fatal(err)
			}
			if !res.Requeue { //nolint:staticcheck // set on a conflict
				break
			}
		}
		got := &api.SwitchArtifactRollout{}
		if err := c.Get(ctx, client.ObjectKeyFromObject(ro), got); err != nil {
			t.Fatal(err)
		}
		return got
	}
	child := func(sw string) *api.SwitchArtifact {
		t.Helper()
		a := &api.SwitchArtifact{}
		if err := c.Get(ctx, client.ObjectKey{Namespace: rolloutNS, Name: sw}, a); err != nil {
			if apierrors.IsNotFound(err) {
				return nil
			}
			t.Fatal(err)
		}
		return a
	}
	confirm := func(sw string, phase string) {
		t.Helper()
		a := child(sw)
		a.Status.ObservedGeneration = a.Generation
		a.Status.RecoveryPhase = phase
		a.Status.Identity = strings.Repeat("9", 64)
		ok := phase == "Confirmed"
		a.Status.ConfigurationVerified, a.Status.RuntimeVerified, a.Status.PersistenceVerified = ok, ok, ok
		if phase == "RolledBack" {
			a.Status.RolledBackGeneration = a.Generation
		}
		if err := c.Status().Update(ctx, a); err != nil {
			t.Fatal(err)
		}
	}

	got := step()
	if got.Status.BatchNumber != 1 || child("sw-1") == nil || child("sw-2") != nil {
		t.Fatalf("first batch %+v", got.Status)
	}
	// The SwitchArtifact as the API server stored and defaulted it declares
	// the template: the switch is not pending again.
	got = step()
	if got.Status.PendingSwitches != 1 || got.Status.BatchNumber != 1 {
		t.Fatalf("defaulted SwitchArtifact taken as pending: %+v", got.Status)
	}
	confirm("sw-1", "Confirmed")
	step()
	confirm("sw-2", "Confirmed")
	got = step()
	expectPhase(t, got, api.ArtifactRolloutComplete, api.ArtifactRolloutReasonComplete)

	// A new build: the generation moves, so the old confirmation does not
	// count for it.
	got.Spec.Template = template(binB)
	if err := c.Update(ctx, got); err != nil {
		t.Fatal(err)
	}
	got = step()
	if a := child("sw-1"); a.Generation != 2 || got.Status.BatchNumber != 3 {
		t.Fatalf("generation %d batch %d", a.Generation, got.Status.BatchNumber)
	}
	got = step()
	expectPhase(t, got, api.ArtifactRolloutProgressing, api.ArtifactRolloutReasonBatchReleased)
	confirm("sw-1", "RolledBack")
	got = step()
	expectPhase(t, got, api.ArtifactRolloutPaused, api.ArtifactRolloutReasonFailed)
	if child("sw-2").Spec.Switchlet.SHA256 != binA {
		t.Fatal("released past a rollback")
	}
}
