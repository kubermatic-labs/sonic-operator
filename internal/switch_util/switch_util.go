// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package switchutil

import (
	"context"
	"errors"
	"fmt"
	"net"

	networkingv1alpha1 "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	agentCli "github.com/kubermatic-labs/sonic-operator/internal/agent/agent_client/client"
)

// AgentAddress returns the gRPC target for a Switch. An empty host and port
// select the client default. net.JoinHostPort brackets IPv6 literals.
func AgentAddress(s *networkingv1alpha1.Switch) (string, error) {
	host, port := s.Spec.Management.Host, s.Spec.Management.Port
	if host == "" && port == "" {
		return "", nil
	}
	if host == "" || port == "" {
		return "", fmt.Errorf("switch %q management endpoint requires both host and port", s.Name)
	}
	return net.JoinHostPort(host, port), nil
}

// ErrSwitchlet is returned instead of an agent client for a Switch in
// ConfigDelivery Switchlet: the manager never dials such a switch.
var ErrSwitchlet = errors.New("the switch receives its configuration as a switchlet (spec.configDelivery: Switchlet); the manager opens no connection to it")

func NewAgentClientForSwitch(ctx context.Context, s *networkingv1alpha1.Switch) (agentCli.SwitchAgentClient, error) {
	if s.UsesSwitchlet() {
		return nil, ErrSwitchlet
	}
	address, err := AgentAddress(s)
	if err != nil {
		return nil, err
	}
	return agentCli.NewDefaultSwitchAgentClient(address, 0)
}

func NewAgentClientFromSwitchRef(ctx context.Context, cli client.Reader, ref *v1.LocalObjectReference, nameSpace string) (agentCli.SwitchAgentClient, error) {
	if ref == nil {
		return nil, nil
	}

	ownerSwitch := &networkingv1alpha1.Switch{}
	err := cli.Get(ctx, types.NamespacedName{
		Name:      ref.Name,
		Namespace: nameSpace,
	}, ownerSwitch)

	if err != nil {
		return nil, err
	}

	return NewAgentClientForSwitch(ctx, ownerSwitch)
}
