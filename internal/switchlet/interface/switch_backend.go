// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package common

import (
	"context"

	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
)

type SwitchBackend interface {
	GetDeviceInfo(ctx context.Context) (*swtypes.SwitchDevice, *swtypes.Status)
	ListInterfaces(ctx context.Context) (*swtypes.InterfaceList, *swtypes.Status)

	GetInterface(ctx context.Context, iface *swtypes.Interface) (*swtypes.Interface, *swtypes.Status)
	GetInterfaceNeighbor(ctx context.Context, iface *swtypes.Interface) (*swtypes.InterfaceNeighbor, *swtypes.Status)

	ListPorts(ctx context.Context) (*swtypes.PortList, *swtypes.Status)
}
