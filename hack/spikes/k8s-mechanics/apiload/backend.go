// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/switchcommand"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet"
	swerrors "github.com/kubermatic-labs/sonic-operator/internal/switchlet/errors"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn"
	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
)

const (
	// applyTime is how long the stub takes to apply a generation, before the
	// switchlet confirms it.
	applyTime = 5 * time.Second
	ports     = 34
)

// backend stands in for the switchlet behind one switchlet. It applies a
// generation once, confirms it as the transaction engine does (a status write
// over a new connection), and remembers it in a file, so that a restarted
// switchlet finds its generation applied. The device facts never change.
type backend struct {
	file      string
	switchlet *switchlet.Switchlet

	mu      sync.Mutex
	applied *txn.Generation
}

var (
	_ switchlet.Applier     = (*backend)(nil)
	_ switchlet.FactsReader = (*backend)(nil)
	_ switchlet.Commander   = (*backend)(nil)
	_ switchlet.Upgrader    = (*backend)(nil)
)

func newBackend(file string) (*backend, error) {
	b := &backend{file: file}
	data, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		return b, nil
	}
	if err != nil {
		return nil, err
	}
	return b, json.Unmarshal(data, &b.applied)
}

func (b *backend) ApplySwitchConfig(ctx context.Context, d *swtypes.SwitchConfigDelivery) (switchlet.ApplyResult, error) {
	select {
	case <-ctx.Done():
		return switchlet.ApplyResult{}, ctx.Err()
	case <-time.After(applyTime):
	}
	g := txn.Generation{UID: d.SwitchConfigUID, Number: d.Generation}
	if err := b.switchlet.Confirm(ctx, g); err != nil {
		return switchlet.ApplyResult{Code: swerrors.INCONCLUSIVE, Message: err.Error()}, nil
	}
	data, err := json.Marshal(g)
	if err != nil {
		return switchlet.ApplyResult{}, err
	}
	if err := os.WriteFile(b.file, data, 0o600); err != nil {
		return switchlet.ApplyResult{}, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.applied = &g
	return switchlet.ApplyResult{Ownership: swtypes.OwnershipKnown}, nil
}

func (b *backend) EngineStatus(context.Context) (txn.Status, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return txn.Status{Applied: b.applied}, nil
}

func (b *backend) Claims(context.Context) ([]string, error)       { return nil, nil }
func (b *backend) OwnershipUnknown(context.Context) (bool, error) { return false, nil }
func (b *backend) RoutingMode(context.Context) (string, error)    { return "Unified", nil }

func (b *backend) GetDeviceInfo(context.Context) (*swtypes.SwitchDevice, *swtypes.Status) {
	return &swtypes.SwitchDevice{LocalMacAddress: "02:00:00:00:00:01", Hwsku: "load", SonicOSVersion: "load"}, nil
}

func (b *backend) Import(context.Context, func(), io.Writer) error {
	return switchcommand.ErrNotSupported
}

func (b *backend) ListInterfaces(context.Context) (*swtypes.InterfaceList, *swtypes.Status) {
	out := &swtypes.InterfaceList{}
	for i := range ports {
		name := fmt.Sprintf("Ethernet%d", 4*i)
		out.Items = append(out.Items, swtypes.Interface{Name: name, NativeName: name, AliasName: fmt.Sprintf("hundredGigE1/%d", i+1),
			MacAddress: "02:00:00:00:00:01", OperationStatus: swtypes.StatusUp, AdminStatus: swtypes.StatusUp})
	}
	return out, nil
}

func (b *backend) ListPorts(context.Context) (*swtypes.PortList, *swtypes.Status) {
	out := &swtypes.PortList{}
	for i := range ports {
		out.Items = append(out.Items, swtypes.Port{Name: fmt.Sprintf("Ethernet%d", 4*i)})
	}
	return out, nil
}

func (b *backend) GetInterfaceNeighbor(context.Context, *swtypes.Interface) (*swtypes.InterfaceNeighbor, *swtypes.Status) {
	return nil, swtypes.NewErrorStatus(swerrors.NOT_FOUND, "no LLDP neighbor")
}

var errStub = errors.New("not part of the load")

func (b *backend) Permits(switchcommand.Definition) error { return switchcommand.ErrNotSupported }
func (b *backend) Run(context.Context, api.SwitchCommandRequest, io.Writer) error {
	return errStub
}
func (b *backend) Observe(context.Context, swtypes.SwitchConfigEntry) (*swtypes.NetworkResult, error) {
	return nil, errStub
}
func (b *backend) BootID() (string, error) { return "load", nil }

func (b *backend) State(context.Context) (*switchlet.UpgradeState, error) {
	return &switchlet.UpgradeState{Enabled: true, Settled: true}, nil
}
func (b *backend) Fetch(context.Context, string, string) error { return errStub }
func (b *backend) Install(context.Context, switchlet.UpgradeRequest) (*switchlet.UpgradeState, error) {
	return nil, errStub
}
func (b *backend) WatchdogState(context.Context) (*switchlet.WatchdogState, error) {
	return &switchlet.WatchdogState{Settled: true}, nil
}
func (b *backend) InstallWatchdog(context.Context, switchlet.UpgradeRequest) (*switchlet.WatchdogState, error) {
	return nil, errStub
}
func (b *backend) Running() (string, error) { return "load", nil }
