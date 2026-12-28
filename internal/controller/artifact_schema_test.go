//go:build integration

// SPDX-License-Identifier: Apache-2.0
package controller

import (
	"path/filepath"
	"strings"
	"testing"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

func TestArtifactSchema(t *testing.T) {
	env := &envtest.Environment{BinaryAssetsDirectory: getFirstFoundEnvTestBinaryDir(), ErrorIfCRDPathMissing: true, CRDDirectoryPaths: []string{filepath.Join("..", "..", "config", "crd", "bases", "sonic.k8c.io_switchartifacts.yaml")}}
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
	if err := c.Create(t.Context(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "artifact-schema"}}); err != nil {
		t.Fatal(err)
	}
	release := func() *api.SwitchArtifact {
		return &api.SwitchArtifact{ObjectMeta: metav1.ObjectMeta{Name: "leaf", Namespace: "artifact-schema"}, Spec: api.SwitchArtifactSpec{SwitchName: "leaf",
			Switchlet: &api.ArtifactSwitchletRelease{URL: "https://releases.example/s", SHA256: strings.Repeat("a", 64)}}}
	}
	for name, change := range map[string]func(*api.SwitchArtifact){
		"without a switchlet": func(a *api.SwitchArtifact) { a.Spec.Switchlet = nil },
		"another name":        func(a *api.SwitchArtifact) { a.Name = "release" },
		"short digest":        func(a *api.SwitchArtifact) { a.Spec.Switchlet.SHA256 = "abc" },
		"password in the URL": func(a *api.SwitchArtifact) { a.Spec.Switchlet.URL = "https://user:secret@releases.example/s" },
		"file URL":            func(a *api.SwitchArtifact) { a.Spec.Switchlet.URL = "file:///etc/passwd" },
	} {
		a := release()
		change(a)
		if err := c.Create(t.Context(), a); !apierrors.IsInvalid(err) {
			t.Errorf("%s accepted: %v", name, err)
		}
	}
	a := release()
	if err := c.Create(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	if a.Spec.ManagementPolicy != "Observe" {
		t.Fatalf("unsafe default %q", a.Spec.ManagementPolicy)
	}
	for name, change := range map[string]func(*api.SwitchArtifact){
		"another switch":    func(a *api.SwitchArtifact) { a.Spec.SwitchName = "other" },
		"switchlet removed": func(a *api.SwitchArtifact) { a.Spec.Switchlet = nil },
	} {
		changed := a.DeepCopy()
		change(changed)
		if err := c.Update(t.Context(), changed); !apierrors.IsInvalid(err) {
			t.Errorf("%s accepted: %v", name, err)
		}
	}
}
