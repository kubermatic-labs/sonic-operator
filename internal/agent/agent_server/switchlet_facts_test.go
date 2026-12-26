// SPDX-License-Identifier: Apache-2.0

package agent_server

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	agenterrors "github.com/kubermatic-labs/sonic-operator/internal/agent/errors"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
	"github.com/kubermatic-labs/sonic-operator/internal/controller"
	switchutil "github.com/kubermatic-labs/sonic-operator/internal/switch_util"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet"
)

// factsBackend adds the reads to the backend of the transaction tests.
type factsBackend struct{ *txBackend }

func (factsBackend) GetDeviceInfo(context.Context) (*agent.SwitchDevice, *agent.Status) {
	return &agent.SwitchDevice{LocalMacAddress: "52:54:00:00:00:01", Hwsku: "Force10-S6000", SonicOSVersion: "202411.1"}, nil
}

func (factsBackend) ListInterfaces(context.Context) (*agent.InterfaceList, *agent.Status) {
	return &agent.InterfaceList{Items: []agent.Interface{
		{Name: "eth1-0", NativeName: "Ethernet4", AdminStatus: agent.StatusDown, OperationStatus: agent.StatusDown},
		{Name: "eth0-0", NativeName: "Ethernet0", AdminStatus: agent.StatusUp, OperationStatus: agent.StatusUp},
	}}, nil
}

func (factsBackend) ListPorts(context.Context) (*agent.PortList, *agent.Status) {
	return &agent.PortList{Items: []agent.Port{{Name: "Ethernet0"}, {Name: "Ethernet4"}}}, nil
}

func (factsBackend) GetInterfaceNeighbor(_ context.Context, i *agent.Interface) (*agent.InterfaceNeighbor, *agent.Status) {
	if i.Name != "Ethernet0" {
		return nil, agent.NewErrorStatus(agenterrors.NOT_FOUND, "no LLDP neighbor")
	}
	return &agent.InterfaceNeighbor{MacAddress: "52:54:00:00:01:01", SystemName: "spine-1", Handle: "eth4-0"}, nil
}

// What lab scenario 010-convergence asks of a switch, for a new one that is
// delivered by its switchlet: with nothing but the Switch, the compiler writes
// its first, empty SwitchConfig, the switchlet reports under its real
// per-switch Role, and the running manager fills the Switch, creates the
// SwitchInterfaces and reports their state. A declared port is then
// delivered. The switch has no address the manager could dial.
func TestSwitchletSwitchConvergesFromNothing(t *testing.T) {
	before := switchutil.SwitchletDeliveryEnabled()
	switchutil.EnableSwitchletDelivery(true)
	t.Cleanup(func() { switchutil.EnableSwitchletDelivery(before) })
	e := newSwitchletEnv(t, "sl-facts", switchletEnvOptions{config: func(e *switchletEnv, c *switchlet.Config) {
		c.Facts, c.FactsInterval = factsBackend{e.backend}, 500*time.Millisecond
	}})
	mgr, err := ctrl.NewManager(e.restConfig, ctrl.Options{Scheme: e.admin.Scheme(), Metrics: metricsserver.Options{BindAddress: "0"}, Controller: config.Controller{SkipNameValidation: new(true)}})
	if err != nil {
		t.Fatal(err)
	}
	for _, setup := range []func(ctrl.Manager) error{
		(&controller.SwitchReconciler{Client: mgr.GetClient(), Scheme: mgr.GetScheme()}).SetupWithManager,
		(&controller.SwitchInterfaceReconciler{Client: mgr.GetClient(), Scheme: mgr.GetScheme(), ObserveOnly: true}).SetupWithManager,
		(&controller.SwitchConfigReconciler{Client: mgr.GetClient()}).SetupWithManager,
	} {
		if err := setup(mgr); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	e.run()

	sw := &api.Switch{}
	eventually(t, "the Switch to converge", func() bool {
		_ = e.admin.Get(ctx, client.ObjectKeyFromObject(e.sw), sw)
		return sw.Status.State == api.SwitchStateReady && sw.Status.SKU == "Force10-S6000" && sw.Status.FirmwareVersion == "202411.1" &&
			sw.Status.MACAddress == "52:54:00:00:00:01" && len(sw.Status.Ports) == 2
	})
	up := &api.SwitchInterface{}
	eventually(t, "the state and neighbor of Ethernet0", func() bool {
		_ = e.admin.Get(ctx, client.ObjectKey{Name: "sl-facts-eth0-0"}, up)
		return up.Status.State == api.SwitchInterfaceStateReady && up.Status.OperationalState == api.OperationStateUp && up.Status.Neighbor.SystemName == "spine-1"
	})
	if !metav1.IsControlledBy(up, sw) {
		t.Fatalf("owners: %+v", up.OwnerReferences)
	}

	// The report settles: nothing writes the SwitchConfig or the interface
	// any more.
	eventually(t, "the empty generation to be applied", func() bool {
		sc := e.switchConfig()
		return sc.Status.AppliedGeneration == sc.Generation
	})
	time.Sleep(time.Second)
	scVersion := e.switchConfig().ResourceVersion
	_ = e.admin.Get(ctx, client.ObjectKeyFromObject(up), up)
	time.Sleep(3 * time.Second)
	again := &api.SwitchInterface{}
	_ = e.admin.Get(ctx, client.ObjectKeyFromObject(up), again)
	if got := e.switchConfig().ResourceVersion; got != scVersion || again.ResourceVersion != up.ResourceVersion {
		t.Fatalf("still written without a change: SwitchConfig %s to %s, SwitchInterface %s to %s", scVersion, got, up.ResourceVersion, again.ResourceVersion)
	}

	// The per-switch Role was not widened: the switch cannot write the
	// objects its facts end up in.
	user, err := e.env.AddUser(envtest.User{Name: e.user, Groups: []string{api.SwitchIdentityGroup}}, e.restConfig)
	if err != nil {
		t.Fatal(err)
	}
	asSwitch, err := client.New(user.Config(), client.Options{Scheme: e.admin.Scheme()})
	if err != nil {
		t.Fatal(err)
	}
	if err := asSwitch.Get(ctx, client.ObjectKeyFromObject(up), &api.SwitchInterface{}); !apierrors.IsForbidden(err) {
		t.Fatalf("%v: the switch may read SwitchInterfaces", err)
	}
	if err := asSwitch.Create(ctx, &api.SwitchInterface{ObjectMeta: metav1.ObjectMeta{Name: "mine"}, Spec: api.SwitchInterfaceSpec{Handle: "eth0-0", SwitchRef: &corev1.LocalObjectReference{Name: "sl-facts"}}}); !apierrors.IsForbidden(err) {
		t.Fatalf("%v: the switch may create SwitchInterfaces", err)
	}
}
