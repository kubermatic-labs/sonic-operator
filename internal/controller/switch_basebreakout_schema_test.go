//go:build integration

// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"path/filepath"
	"testing"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

func TestSwitchBaseBreakoutSchema(t *testing.T) {
	env := &envtest.Environment{BinaryAssetsDirectory: getFirstFoundEnvTestBinaryDir(), CRDDirectoryPaths: []string{filepath.Join("..", "..", "config", "crd", "bases", "sonic.k8c.io_switches.yaml")}, ErrorIfCRDPathMissing: true}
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
	if err := api.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		breakouts []api.BaseBreakout
		valid     bool
	}{
		"modes":        {[]api.BaseBreakout{{Port: "Ethernet0", Mode: "4x25G[10G]"}, {Port: "Ethernet8", Mode: "2x25G(2)+1x50G(2)"}}, true},
		"alias":        {[]api.BaseBreakout{{Port: "etp1", Mode: "4x25G"}}, false},
		"leading-zero": {[]api.BaseBreakout{{Port: "Ethernet00", Mode: "4x25G"}}, false},
		"no-mode":      {[]api.BaseBreakout{{Port: "Ethernet0"}}, false},
		"not-a-mode":   {[]api.BaseBreakout{{Port: "Ethernet0", Mode: "25G"}}, false},
		"duplicate":    {[]api.BaseBreakout{{Port: "Ethernet0", Mode: "4x25G"}, {Port: "Ethernet0", Mode: "2x50G"}}, false},
	} {
		sw := &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: api.SwitchSpec{
			Management: api.Management{Host: "192.0.2.1", Port: "57400"}, MacAddress: "aa:bb:cc:00:00:01",
			BaseConfiguration: &api.BaseConfiguration{Breakouts: tc.breakouts}}}
		if err := c.Create(t.Context(), sw); (err == nil) != tc.valid || err != nil && !apierrors.IsInvalid(err) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
