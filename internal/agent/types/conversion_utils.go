// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package types

import (
	"fmt"
	"strings"

	pb "github.com/kubermatic-labs/sonic-operator/internal/agent/agentpb"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

func ProtoStatusToStatus(pbStatus *pb.Status) Status {
	if pbStatus == nil {
		return Status{
			Code:    0,
			Message: "",
		}
	}
	return Status{
		Code:    pbStatus.Code,
		Message: pbStatus.Message,
	}
}

// SwitchConfigOwnershipToProto converts the ownership section of a delivery.
func SwitchConfigOwnershipToProto(o *SwitchConfigOwnership) *pb.SwitchConfigOwnership {
	if o == nil {
		return nil
	}
	out := &pb.SwitchConfigOwnership{Claims: append([]string(nil), o.Claims...), ConfirmedGeneration: o.ConfirmedGeneration}
	for _, t := range o.Observed {
		out.Observed = append(out.Observed, &pb.SwitchConfigObservedTable{Table: t.Table, Keys: append([]string(nil), t.Keys...)})
	}
	for _, k := range o.Shared {
		out.Shared = append(out.Shared, &pb.SwitchConfigSharedKey{Table: k.Table, Key: k.Key, Fields: append([]string(nil), k.Fields...)})
	}
	return out
}

// SwitchConfigOwnershipFromProto converts the wire ownership section.
func SwitchConfigOwnershipFromProto(o *pb.SwitchConfigOwnership) *SwitchConfigOwnership {
	if o == nil {
		return nil
	}
	out := &SwitchConfigOwnership{Claims: append([]string(nil), o.GetClaims()...), ConfirmedGeneration: o.GetConfirmedGeneration()}
	for _, t := range o.GetObserved() {
		out.Observed = append(out.Observed, SwitchConfigObservedTable{Table: t.GetTable(), Keys: append([]string(nil), t.GetKeys()...)})
	}
	for _, k := range o.GetShared() {
		out.Shared = append(out.Shared, SwitchConfigSharedKey{Table: k.GetTable(), Key: k.GetKey(), Fields: append([]string(nil), k.GetFields()...)})
	}
	return out
}

func ValidateDeviceStatusStr(status string) (string, error) {
	if status != "up" && status != "down" {
		return "", fmt.Errorf("invalid device status: %s, it has to be 'up' or 'down'", status)
	}
	return status, nil
}

func AgentDeviceStatusToAPIAdminState(deviceStatus DeviceStatus) (api.AdminState, error) {
	switch deviceStatus {
	case StatusUp:
		return api.AdminStateUp, nil
	case StatusDown:
		return api.AdminStateDown, nil
	default:
		return api.AdminStateUnknown, fmt.Errorf("unknown device status: %s", deviceStatus)
	}
}

func APIAdminStateToAgentDeviceStatus(adminState api.AdminState) (DeviceStatus, error) {
	switch adminState {
	case api.AdminStateUp:
		return StatusUp, nil
	case api.AdminStateDown:
		return StatusDown, nil
	default:
		return StatusUnknown, fmt.Errorf("unknown admin state: %s", adminState)
	}
}

func AgentDeviceStatusToAPIOperationState(deviceStatus DeviceStatus) (api.OperationState, error) {
	switch deviceStatus {
	case StatusUp:
		return api.OperationStateUp, nil
	case StatusDown:
		return api.OperationStateDown, nil
	default:
		return api.OperationStateUnknown, fmt.Errorf("unknown device status: %s", deviceStatus)
	}
}

func APIOperationStateToAgentDeviceStatus(opState api.OperationState) (DeviceStatus, error) {
	switch opState {
	case api.OperationStateUp:
		return StatusUp, nil
	case api.OperationStateDown:
		return StatusDown, nil
	default:
		return StatusUnknown, fmt.Errorf("unknown operation state: %s", opState)
	}
}

func NativeNameToAbstractName(nativeName string) (string, error) {

	if strings.HasPrefix(nativeName, "Ethernet") {
		var port, vport int
		number := strings.TrimPrefix(nativeName, "Ethernet")
		if _, err := fmt.Sscanf(number, "%d", &port); err != nil {
			return "", fmt.Errorf("failed to parse interface number %q: %v", number, err)
		}
		vport = port % 4
		port = port / 4
		return fmt.Sprintf("eth%d-%d", port, vport), nil
	}
	return "", fmt.Errorf("unknown native interface name: %s", nativeName)

}
func AbstractNameToNativeName(abstractName string) (string, error) {
	if strings.HasPrefix(abstractName, "eth") {
		var port, vport int
		if _, err := fmt.Sscanf(abstractName, "eth%d-%d", &port, &vport); err != nil {
			return "", fmt.Errorf("failed to parse abstract interface name %q: %v", abstractName, err)
		}
		return fmt.Sprintf("Ethernet%d", 4*port+vport), nil
	}
	return "", fmt.Errorf("unknown abstract interface name: %s", abstractName)
}
