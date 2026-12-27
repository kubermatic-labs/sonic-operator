// SPDX-License-Identifier: Apache-2.0

package controller

import (
	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
)

// switchConfigDelivers reports whether writes of kind go through
// SwitchConfig delivery when it is enabled (agent.SwitchConfigDeliveredKind).
// Each such kind is a network kind whose complete pre-write check sequence
// (NetworkReconciler) runs for the delivery and whose last checks are
// repeated immediately before the generation is sent. The agent uses the
// same list to decide which pending network operations a delivery may
// complete.
//
// The admin state of a SwitchInterface with the manage-admin-state
// annotation is part of its Port entry (withManagedAdminState), so it is
// verified, rolled back and staged with the generation; the SwitchInterface
// reconciler then only observes it.
//
// What stays on its own write path:
//   - FRRMigration: the write is approved against an observation taken in the
//     same reconcile.
//   - an authoritative VLAN and PortBreakout: they use their own agent RPCs,
//     journals and recovery, not EnsureNetworkResource.
//
// SwitchManagement and SwitchSystem are delivered (stageHost): their entry
// carries the host request, and the agent applies it only inside its
// transaction engine. The host reconciler then only observes them.
func switchConfigDelivers(kind string) bool { return agent.SwitchConfigDeliveredKind(kind) }

// deliversSource reports whether the delivery writes the object: its kind is
// delivered and, for a SwitchInterface, it manages speed, MTU or FEC, or its
// admin state.
func deliversSource(s compileSource) bool {
	port, ok := s.Obj.(*api.SwitchInterface)
	return switchConfigDelivers(s.Kind) && (!ok || (port.Spec.ManagementPolicy == api.NetworkManagementPolicyManage && managesPortFields(port)) || portAdminManaged(port))
}

func managesPortFields(port *api.SwitchInterface) bool {
	return port.Spec.Speed != nil || port.Spec.MTU != nil || port.Spec.FEC != ""
}
