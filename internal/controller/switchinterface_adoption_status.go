// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	interfaceManageAdminAnnotation  = "sonic.k8c.io/manage-admin-state"
	interfaceAdminRequestAnnotation = "sonic.k8c.io/admin-state-request"
)

// The ordered JSON tuple is the external admin-intent digest contract. A request
// token supplies freshness for annotation-only changes, which have no new spec
// generation. It must be unique per adoption attempt; it is not a credential.
// The last element was the manager flag --observe-only, which does not hold
// back a switchlet.
func interfaceAdminDigest(i *api.SwitchInterface) string {
	switchName := ""
	if i.Spec.SwitchRef != nil {
		switchName = i.Spec.SwitchRef.Name
	}
	data, _ := json.Marshal([]any{string(i.UID), i.Generation, switchName, i.Spec.Handle, i.Spec.NativeName, string(i.Spec.AdminState), i.Annotations[interfaceManageAdminAnnotation], i.Annotations[interfaceAdminRequestAnnotation], false})
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

// portAdminRequested reports whether i has the annotation
// sonic.k8c.io/manage-admin-state=true.
func portAdminRequested(i *api.SwitchInterface) bool {
	return i.Annotations[interfaceManageAdminAnnotation] == "true"
}

// portAdminManaged reports whether obj is a SwitchInterface whose admin state
// the operator manages: it has the annotation and managementPolicy Manage.
// With Observe, which is also the default, the annotation has no effect.
func portAdminManaged(obj client.Object) bool {
	i, ok := obj.(*api.SwitchInterface)
	return ok && portAdminRequested(i) && i.Spec.ManagementPolicy == api.NetworkManagementPolicyManage
}
