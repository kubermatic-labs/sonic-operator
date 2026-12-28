// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"fmt"
	"slices"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
)

// mappingSelector parses the mappingSelector of a SwitchEVPN or
// SwitchEVPNPeer. A nil selector selects nothing.
func mappingSelector(s *metav1.LabelSelector) (labels.Selector, error) {
	if s == nil {
		return labels.Nothing(), nil
	}
	sel, err := metav1.LabelSelectorAsSelector(s)
	if err != nil {
		return nil, fmt.Errorf("invalid mappingSelector: %w", err)
	}
	if sel.Empty() {
		return nil, fmt.Errorf("mappingSelector must not be empty: it would select every mapping of the switch")
	}
	return sel, nil
}

func vlanVNIOverlap(a, b *api.SwitchVLANVNI) bool {
	if a.Spec.VLANID == b.Spec.VLANID || a.Spec.VNI == b.Spec.VNI || a.Spec.RouteDistinguisher == b.Spec.RouteDistinguisher {
		return true
	}
	for _, targets := range [][]api.RouteIdentifier{a.Spec.ImportRouteTargets, a.Spec.ExportRouteTargets} {
		for _, rt := range targets {
			if slices.Contains(b.Spec.ImportRouteTargets, rt) || slices.Contains(b.Spec.ExportRouteTargets, rt) {
				return true
			}
		}
	}
	return false
}
