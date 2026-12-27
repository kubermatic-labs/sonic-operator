// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"fmt"
	"slices"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
)

// selectedMapping is a mapping that the mappingSelector of an EVPN object
// selected into a SwitchConfig generation, as the compiler saw it.
type selectedMapping struct {
	Name       string
	UID        types.UID
	Generation int64
}

// selectedMappings returns the SwitchVLANVNIs named in names as the compiler
// saw them in sources: name, UID and generation. A name without a source is
// returned without UID, which no live object matches.
func selectedMappings(sources []compileSource, names []string) []selectedMapping {
	out := make([]selectedMapping, 0, len(names))
	for _, name := range names {
		m := selectedMapping{Name: name}
		for _, s := range sources {
			if s.Kind == "VLANVNI" && s.Obj.GetName() == name {
				m.UID, m.Generation = s.Obj.GetUID(), s.Obj.GetGeneration()
				break
			}
		}
		out = append(out, m)
	}
	return out
}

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
