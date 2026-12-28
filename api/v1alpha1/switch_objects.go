// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	"strconv"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// The per-switch objects in SwitchConfigNamespace: the SwitchConfig, the
// Secret, the Lease and the SwitchCommand of a switch have one name,
// Switch.ObjectName. It contains the provisioning generation, because Kubernetes
// checks a watch only when it is opened: a watch that a revoked identity opened
// before spec.provisioningGeneration was bumped goes on for as long as
// kube-apiserver keeps it. It is on the name of its own generation, so it sees
// those objects being deleted and nothing of the next generation.
//
// SwitchArtifact is not one of them. It keeps the name of the switch.

// SwitchLabel on a per-switch object names its Switch.
const SwitchLabel = "sonic.k8c.io/switch"

// SwitchObjectName returns the name of the per-switch objects of a provisioning
// generation: <switch>-g<generation>, or the name of the switch for generation
// 0, of a switch that does not enroll. Use Switch.ObjectName for the name a
// switch uses: one that an earlier release enrolled keeps the name of the switch
// until its generation is bumped.
func SwitchObjectName(switchName string, provisioningGeneration int64) string {
	if provisioningGeneration <= 0 {
		return switchName
	}
	return switchName + "-g" + strconv.FormatInt(provisioningGeneration, 10)
}

// ParseSwitchObjectName splits a name SwitchObjectName returned for a generation
// above 0. The name of a switch can have the same form: a-g2 is generation 2 of
// a, or a switch named a-g2.
func ParseSwitchObjectName(name string) (switchName string, provisioningGeneration int64, ok bool) {
	i := strings.LastIndex(name, "-g")
	if i <= 0 {
		return "", 0, false
	}
	digits := name[i+len("-g"):]
	gen, err := strconv.ParseInt(digits, 10, 64)
	if err != nil || gen <= 0 || strconv.FormatInt(gen, 10) != digits {
		return "", 0, false
	}
	return name[:i], gen, true
}

// IsSwitchObjectName reports whether name is one the per-switch objects of the
// switch may have, at any provisioning generation.
func IsSwitchObjectName(switchName, name string) bool {
	if name == switchName {
		return true
	}
	of, _, ok := ParseSwitchObjectName(name)
	return ok && of == switchName
}

// RecordedObjectName returns the name that status.switchObjects records for the
// current provisioning generation. A record of another generation, or of a name
// the switch cannot have, is none.
func (s *Switch) RecordedObjectName() (string, bool) {
	r, gen := s.Status.SwitchObjects, s.Spec.ProvisioningGeneration
	if r == nil || gen <= 0 || r.ProvisioningGeneration != gen || (r.Name != s.Name && r.Name != SwitchObjectName(s.Name, gen)) {
		return "", false
	}
	return r.Name, true
}

// ObjectName returns the name of the switch's per-switch objects at its current
// provisioning generation. It is the recorded one; without a record, the name of
// the switch if the generation is enrolled, because only releases before the
// record enrolled a switch without one, and otherwise the name that the record
// will have.
func (s *Switch) ObjectName() string {
	if name, ok := s.RecordedObjectName(); ok {
		return name
	}
	gen := s.Spec.ProvisioningGeneration
	if gen > 0 && s.Status.EnrolledProvisioningGeneration == gen {
		return s.Name
	}
	return SwitchObjectName(s.Name, gen)
}

// SwitchOfObject returns the name of the Switch a per-switch object belongs to:
// its controller, or without one the switch its label names, or its own name.
func SwitchOfObject(obj metav1.Object) string {
	if ref := metav1.GetControllerOf(obj); ref != nil && ref.Kind == "Switch" && strings.HasPrefix(ref.APIVersion, GroupVersion.Group+"/") {
		return ref.Name
	}
	if name := obj.GetLabels()[SwitchLabel]; name != "" {
		return name
	}
	return obj.GetName()
}
