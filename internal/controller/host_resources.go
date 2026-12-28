// SPDX-License-Identifier: Apache-2.0
package controller

import (
	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func hostFields(obj client.Object) (*api.NetworkResourceSpec, *api.HostResourceStatus) {
	switch o := obj.(type) {
	case *api.SwitchManagement:
		return &o.Spec.NetworkResourceSpec, &o.Status
	case *api.SwitchSystem:
		return &o.Spec.NetworkResourceSpec, &o.Status
	}
	panic("unsupported host resource")
}
