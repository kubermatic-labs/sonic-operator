// SPDX-License-Identifier: Apache-2.0

package v1alpha1

// SwitchConfigMaxInterfaces is the most entries of status.interfaces of a
// SwitchConfig. A switchlet leaves out further ports, highest number first.
const SwitchConfigMaxInterfaces = 1024

// SwitchConditionDeviceReported tells whether the device facts in the status
// of a Switch in ConfigDelivery Switchlet (MAC address, SKU, firmware and
// ports) are those its switchlet reports now. It is Unknown while there is no
// report or the switchlet is not connected; the facts are then the last ones
// it reported. It is False when a part of the report was not taken over.
const SwitchConditionDeviceReported = "DeviceReported"

// SwitchInterfaceConditionObserved tells whether the observed states of a
// SwitchInterface of a switch in ConfigDelivery Switchlet are those its
// switchlet reports now. It is Unknown while there is no report or the
// switchlet is not connected; the states are then the last ones it reported.
// It is False when the report does not list the port.
const SwitchInterfaceConditionObserved = "Observed"

// SwitchConfigDeviceStatus are the facts of the device that the switchlet
// read last. The manager copies them into the Switch status.
type SwitchConfigDeviceStatus struct {
	// MACAddress is the MAC address of the switch.
	// +optional
	// +kubebuilder:validation:MaxLength=17
	MACAddress string `json:"macAddress,omitempty"`
	// SKU is the hardware SKU of the switch.
	// +optional
	// +kubebuilder:validation:MaxLength=128
	SKU string `json:"sku,omitempty"`
	// FirmwareVersion is the SONiC version running on the switch.
	// +optional
	// +kubebuilder:validation:MaxLength=128
	FirmwareVersion string `json:"firmwareVersion,omitempty"`
}

// SwitchConfigInterfaceStatus is what the switchlet read last about one port.
// The manager copies it into the status of the port's SwitchInterface, which
// it creates if there is none.
type SwitchConfigInterfaceStatus struct {
	// Name is the native name of the port, such as Ethernet0.
	// +required
	// +kubebuilder:validation:MaxLength=15
	// +kubebuilder:validation:Pattern=`^Ethernet(0|[1-9][0-9]*)$`
	Name string `json:"name"`
	// AdminState is the configured administrative state of the port.
	// +optional
	// +kubebuilder:validation:Enum=Up;Down;Unknown
	AdminState AdminState `json:"adminState,omitempty"`
	// OperationalState is the operational state of the port.
	// +optional
	// +kubebuilder:validation:Enum=Up;Down;Unknown
	OperationalState OperationState `json:"operationalState,omitempty"`
	// AliasName is the configured alias of the port.
	// +optional
	// +kubebuilder:validation:MaxLength=64
	AliasName string `json:"aliasName,omitempty"`
	// MACAddress is the MAC address of the port.
	// +optional
	// +kubebuilder:validation:MaxLength=17
	MACAddress string `json:"macAddress,omitempty"`
	// PhysicalPort is true for the interface that stands for a front-panel
	// port: every port, but of a broken-out port only the first interface.
	// These are the ports of the Switch status.
	// +optional
	PhysicalPort bool `json:"physicalPort,omitempty"`
	// Neighbor is the LLDP neighbor of the port, if any.
	// +optional
	Neighbor *Neighbor `json:"neighbor,omitempty"`
}
