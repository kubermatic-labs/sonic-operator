// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	agentclient "github.com/kubermatic-labs/sonic-operator/internal/agent/agent_client/client"
	switchutil "github.com/kubermatic-labs/sonic-operator/internal/switch_util"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// reasonTargetBound: the target binding was persisted; nothing was written
	// to the switch in the same reconcile.
	reasonTargetBound = "TargetBound"

	targetReboundMessage = "The agent reports the spec.macAddress that was set on the Switch after the object was bound; the object is bound again. Nothing was written to the switch; retry before writing"
)

// errTargetRebound ends a recovery that only bound the object again. The
// recorded operation is recovered by the next reconcile.
var errTargetRebound = errors.New("target bound again; retry the recovery")

type agentClientFactory func(context.Context, client.Reader, *corev1.LocalObjectReference, string) (agentclient.SwitchAgentClient, error)

// targetRebind is a target binding that does not match its Switch.
type targetRebind struct {
	reader  client.Reader
	factory agentClientFactory
	sw      *api.Switch
	// saved is the persisted binding, and identity computes the binding of the
	// same object and target to a Switch.
	saved    string
	identity func(*api.Switch) string
	// annotation holds the binding; covers names what else it covers.
	annotation, covers string
}

// macFilledIn reports whether the binding differs from the Switch only in
// that spec.macAddress was empty when the object was bound and is set now.
func (t *targetRebind) macFilledIn() bool {
	if t.saved == "" || t.sw.Spec.MacAddress == "" {
		return false
	}
	before := t.sw.DeepCopy()
	before.Spec.MacAddress = ""
	return t.identity(before) == t.saved
}

// confirm returns nil when the object may be bound to the Switch as it is
// now: only an empty spec.macAddress was filled in, and the agent at the bound
// endpoint reports that MAC address in this reconcile. Every other difference
// is refused, because it can be a replaced switch.
func (t *targetRebind) confirm(ctx context.Context) error {
	if !t.macFilledIn() {
		return fmt.Errorf("switch identity, endpoint or target binding changed: annotation %s is a hash of the object's UID, the Switch's name, UID, spec.management and spec.macAddress, and %s, and at least one of them differs from when the object was bound. "+
			"Restore the original values and keep the annotation; for a replaced switch (another Switch UID or MAC address), create a new object", t.annotation, t.covers)
	}
	if err := t.askAgent(ctx); err != nil {
		return fmt.Errorf("spec.macAddress of Switch %s was set to %s after the object was bound; the object is bound again only when the agent at %s reports that MAC address, and this is not confirmed: %w",
			t.sw.Name, t.sw.Spec.MacAddress, networkEndpoint(t.sw), err)
	}
	current := &api.Switch{}
	if err := t.reader.Get(ctx, client.ObjectKeyFromObject(t.sw), current); err != nil {
		return err
	}
	if !current.DeletionTimestamp.IsZero() || t.identity(current) != t.identity(t.sw) {
		return fmt.Errorf("switch identity or endpoint changed while its MAC address was confirmed; retry without binding")
	}
	return nil
}

// askAgent checks the MAC address over a connection of its own to the
// endpoint of the Switch snapshot. Switch status is never used as evidence.
func (t *targetRebind) askAgent(ctx context.Context) (retErr error) {
	if switchutil.DeliveredBySwitchlet(t.sw) {
		return fmt.Errorf("the switch is delivered by its switchlet (spec.configDelivery: Switchlet) and the manager never dials it. "+
			"Set spec.configDelivery of Switch %s to Push until the object is bound again", t.sw.Name)
	}
	factory := t.factory
	if factory == nil {
		factory = switchutil.NewAgentClientFromSwitchRef
	}
	a, err := factory(ctx, networkBoundReader{Reader: t.reader, target: t.sw}, &corev1.LocalObjectReference{Name: t.sw.Name}, "")
	if err != nil {
		return fmt.Errorf("connect to the agent: %w", err)
	}
	if a == nil || (reflect.ValueOf(a).Kind() == reflect.Pointer && reflect.ValueOf(a).IsNil()) {
		return fmt.Errorf("agent client is nil")
	}
	defer func() { retErr = errors.Join(retErr, closeAgentClient(a)) }()
	readCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	device, err := a.GetDeviceInfo(readCtx)
	if err != nil {
		return fmt.Errorf("the agent did not answer; make it reachable: %w", err)
	}
	if device == nil || device.Status.Code != 0 || device.LocalMacAddress == "" {
		return fmt.Errorf("the agent reports no MAC address; check DEVICE_METADATA|localhost mac on the switch")
	}
	if !strings.EqualFold(device.LocalMacAddress, t.sw.Spec.MacAddress) {
		return fmt.Errorf("the agent reports MAC address %s. Correct spec.macAddress if it is wrong; for a replaced switch, create a new object", device.LocalMacAddress)
	}
	return nil
}

// persistBinding writes only the binding annotation, under an optimistic lock.
// The status and every other change the caller holds in obj stay as they are.
func persistBinding(ctx context.Context, c client.Client, obj client.Object, annotation, binding string) error {
	updated := obj.DeepCopyObject().(client.Object)
	annotations := updated.GetAnnotations()
	if annotations == nil {
		annotations = map[string]string{}
	}
	annotations[annotation] = binding
	updated.SetAnnotations(annotations)
	if err := c.Patch(ctx, updated, client.MergeFromWithOptions(obj, client.MergeFromWithOptimisticLock{})); err != nil {
		return fmt.Errorf("bind the object again: %w", err)
	}
	obj.SetAnnotations(updated.GetAnnotations())
	obj.SetResourceVersion(updated.GetResourceVersion())
	return nil
}

// staleTarget returns the binding to compare for the kinds that keep it in an
// annotation and in status.targetIdentity. The annotation is written first, so
// an interrupted rebind leaves the old value in the status alone. Any other
// disagreement returns "", which is never bound again.
func staleTarget(annotation, status, identity string) string {
	switch {
	case annotation == identity:
		return status
	case status == "" || status == annotation:
		return annotation
	}
	return ""
}

// networkTargetRebind describes the binding of a network object to sw.
func (r *NetworkReconciler) networkTargetRebind(obj client.Object, sw *api.Switch, kind, target string) *targetRebind {
	return &targetRebind{
		reader: r.APIReader, factory: r.NewAgentClient, sw: sw, saved: obj.GetAnnotations()[networkTargetAnnotation],
		identity:   func(s *api.Switch) string { return networkBinding(obj, s, kind, target) },
		annotation: networkTargetAnnotation, covers: fmt.Sprintf("the %s target %q", kind, target),
	}
}

// rebindNetwork binds a network object again (targetRebind.confirm). The
// recorded request and the recovery finalizer stay, so that a recorded
// operation is still recovered, at the same endpoint of the same Switch.
func (r *NetworkReconciler) rebindNetwork(ctx context.Context, obj client.Object, sw *api.Switch, target string) error {
	if err := r.networkTargetRebind(obj, sw, r.Kind, target).confirm(ctx); err != nil {
		return err
	}
	return persistBinding(ctx, r.Client, obj, networkTargetAnnotation, networkBinding(obj, sw, r.Kind, target))
}

// checkPeerBinding refuses another object that this one depends on while its
// binding does not match its Switch. Only its own reconcile binds it again.
func (r *NetworkReconciler) checkPeerBinding(obj client.Object, sw *api.Switch, kind, target string) error {
	saved := obj.GetAnnotations()[networkTargetAnnotation]
	if saved == "" || saved == networkBinding(obj, sw, kind, target) {
		return nil
	}
	if r.networkTargetRebind(obj, sw, kind, target).macFilledIn() {
		return fmt.Errorf("%s %q was bound before spec.macAddress of Switch %s was set; waiting until it is bound again, see its conditions", kind, obj.GetName(), sw.Name)
	}
	return fmt.Errorf("the target binding of %s %q changed; see its conditions", kind, obj.GetName())
}
