// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

// The name of a switch's own objects in sonic-switches (Switch.ObjectName)
// changes with spec.provisioningGeneration. The compiler then moves them:
//
//  1. The Secret and the SwitchConfig are created under the new name with
//     the content of the old ones. Nothing is written to the old ones: the
//     revoked identity may still watch them.
//  2. The old SwitchConfig, Secret, SwitchCommand and Lease are deleted.
//  3. The compiler goes on with the new SwitchConfig, as it would with the old
//     one.
//
// So a change that a pause or a staged rollout holds back stays held, and the
// switch gets the configuration it had. On the switch the new object is a new
// UID with generations from 1: the switchlet applies it as one more
// transaction, and what the switch owns is recorded independently of the UID.

// switchDriverAnnotation on a SwitchConfig holds what the switchlet had
// reported in the status of the SwitchConfig it was moved from (a
// switchDriverRecord). Only the switch writes the status, so the new
// SwitchConfig has none until the switchlet reports again. Without this the
// compiler would take the switch for one with an unknown switchlet meanwhile, and
// drop what only some switchlets support from the spec.
const switchDriverAnnotation = "sonic.k8c.io/previous-driver"

type switchDriverRecord struct {
	SupportedSchemaVersions []int32  `json:"supportedSchemaVersions,omitempty"`
	Capabilities            []string `json:"capabilities,omitempty"`
}

// reportedDriver returns the schema versions and capabilities that the
// switchlet reported in the status of sc, or, until it reported there, before
// sc was moved.
func reportedDriver(sc *api.SwitchConfig) switchDriverRecord {
	if sc == nil {
		return switchDriverRecord{}
	}
	if sc.Status.Driver != nil || len(sc.Status.SupportedSchemaVersions) > 0 {
		r := switchDriverRecord{SupportedSchemaVersions: sc.Status.SupportedSchemaVersions}
		if sc.Status.Driver != nil {
			r.Capabilities = sc.Status.Driver.Capabilities
		}
		return r
	}
	var r switchDriverRecord
	if raw := sc.Annotations[switchDriverAnnotation]; raw == "" || json.Unmarshal([]byte(raw), &r) != nil {
		return switchDriverRecord{}
	}
	return r
}

// controllingSwitch returns the reference to the Switch that controls obj, or nil.
func controllingSwitch(obj client.Object) *metav1.OwnerReference {
	ref := metav1.GetControllerOf(obj)
	if ref == nil || ref.Kind != "Switch" || ref.APIVersion != api.GroupVersion.String() {
		return nil
	}
	return ref
}

// switchObjectRequest maps a per-switch object to its Switch.
func switchObjectRequest(obj client.Object) reconcile.Request {
	return reconcile.Request{NamespacedName: client.ObjectKey{Name: api.SwitchOfObject(obj)}}
}

// switchObjectHolder returns the name of another Switch that uses the name of
// sw's own objects, or "". Only a switch that has its own name on its objects can
// collide with a generation of another one: a switch a-g2 that does not enroll,
// or that an earlier release enrolled, with generation 2 of a switch a. The one
// whose SwitchConfig exists has the name; without one, neither gets it.
func switchObjectHolder(ctx context.Context, reader client.Reader, namespace string, sw *api.Switch) (string, error) {
	name := sw.ObjectName()
	sc := &api.SwitchConfig{}
	err := reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, sc)
	if err == nil {
		if ref := controllingSwitch(sc); ref != nil && ref.Name != sw.Name {
			return ref.Name, nil
		}
		return "", nil
	}
	if !apierrors.IsNotFound(err) {
		return "", fmt.Errorf("get SwitchConfig %s/%s: %w", namespace, name, err)
	}
	candidate := name
	if name == sw.Name {
		of, _, ok := api.ParseSwitchObjectName(name)
		if !ok {
			return "", nil
		}
		candidate = of
	}
	other := &api.Switch{}
	if err := reader.Get(ctx, client.ObjectKey{Name: candidate}, other); err != nil {
		if apierrors.IsNotFound(err) {
			return "", nil
		}
		return "", fmt.Errorf("get Switch %s: %w", candidate, err)
	}
	if other.Name != sw.Name && other.ObjectName() == name {
		return other.Name, nil
	}
	return "", nil
}

func switchObjectConflictMessage(sw *api.Switch, namespace, holder string) string {
	return fmt.Sprintf("Switch %s uses the name %s/%s, which the objects of Switch %s have at provisioning generation %d. Set spec.provisioningGeneration of Switch %s to the next value, or give one of the two another name",
		holder, namespace, sw.ObjectName(), sw.Name, sw.Spec.ProvisioningGeneration, sw.Name)
}

// switchConfigOf returns the SwitchConfig of sw among configs, by the name
// of its current generation or, while it was not moved there yet, an earlier one.
func switchConfigOf(configs []api.SwitchConfig, sw *api.Switch) *api.SwitchConfig {
	for i := range configs {
		if configs[i].Name == sw.ObjectName() && api.SwitchOfObject(&configs[i]) == sw.Name {
			return &configs[i]
		}
	}
	if previous := previousSwitchConfigs(configs, sw); len(previous) > 0 {
		return previous[0]
	}
	return nil
}

// previousSwitchConfigs returns the SwitchConfigs of sw under the names of
// earlier generations, the latest first. Only the names the compiler gives and
// only objects this Switch controls count: one of an earlier Switch of the same
// name is garbage collected.
func previousSwitchConfigs(configs []api.SwitchConfig, sw *api.Switch) []*api.SwitchConfig {
	current := sw.ObjectName()
	var out []*api.SwitchConfig
	for i := range configs {
		sc := &configs[i]
		if ref := controllingSwitch(sc); sc.Name == current || !api.IsSwitchObjectName(sw.Name, sc.Name) || ref == nil || ref.UID != sw.UID {
			continue
		}
		out = append(out, sc)
	}
	generation := func(sc *api.SwitchConfig) int64 {
		if sc.Name == sw.Name {
			return 0
		}
		_, gen, _ := api.ParseSwitchObjectName(sc.Name)
		return gen
	}
	slices.SortFunc(out, func(a, b *api.SwitchConfig) int { return int(max(min(generation(b)-generation(a), 1), -1)) })
	return out
}

// moveSwitchObjects moves the objects of sw from the names of earlier
// provisioning generations to the current one. It returns the SwitchConfig it
// created, or nil if there was nothing to move. Every step can be repeated: the
// old SwitchConfig, by which the rest is found, is deleted last. left is why old
// objects could not be deleted; nothing new is written to them, so it does not
// hold up the new ones.
func (r *SwitchConfigReconciler) moveSwitchObjects(ctx context.Context, sw *api.Switch) (created *api.SwitchConfig, left, err error) {
	// Only read, and every SwitchConfig of the fleet: not copied.
	cached := &api.SwitchConfigList{}
	if err := r.List(ctx, cached, client.InNamespace(r.namespace()), client.UnsafeDisableDeepCopy); err != nil {
		return nil, nil, fmt.Errorf("list SwitchConfigs: %w", err)
	}
	previous := previousSwitchConfigs(cached.Items, sw)
	if len(previous) == 0 {
		return nil, nil, nil
	}
	// The name comes from the Switch, and what is moved and deleted from the
	// SwitchConfigs: neither from the cache.
	fresh := &api.Switch{}
	if err := r.reader().Get(ctx, client.ObjectKeyFromObject(sw), fresh); err != nil {
		return nil, nil, fmt.Errorf("get Switch %s: %w", sw.Name, err)
	}
	if fresh.UID != sw.UID || fresh.ObjectName() != sw.ObjectName() {
		return nil, nil, fmt.Errorf("the Switch %s changed while its objects were moved to %s; trying again", sw.Name, sw.ObjectName())
	}
	name := sw.ObjectName()
	for _, p := range previous {
		old := &api.SwitchConfig{}
		if err := r.reader().Get(ctx, client.ObjectKeyFromObject(p), old); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return nil, left, fmt.Errorf("get SwitchConfig %s/%s: %w", p.Namespace, p.Name, err)
		}
		if len(previousSwitchConfigs([]api.SwitchConfig{*old}, sw)) == 0 {
			continue
		}
		if created == nil {
			sc, err := r.copySwitchObjects(ctx, sw, old)
			if err != nil {
				return nil, left, err
			}
			created = sc
		}
		if err := r.deleteSwitchObjects(ctx, sw, old); err != nil {
			left = errors.Join(left, err)
			continue
		}
		logf.FromContext(ctx).Info("Moved the objects of the switch to the name of its provisioning generation", "from", old.Name, "to", name)
	}
	return created, left, nil
}

// copySwitchObjects creates the Secret and the SwitchConfig of sw under their
// current name with the content of old and its Secret, unless they exist, and
// returns the SwitchConfig.
func (r *SwitchConfigReconciler) copySwitchObjects(ctx context.Context, sw *api.Switch, old *api.SwitchConfig) (*api.SwitchConfig, error) {
	key := client.ObjectKey{Namespace: r.namespace(), Name: sw.ObjectName()}
	existing := &api.SwitchConfig{}
	switch err := r.reader().Get(ctx, key, existing); {
	case err == nil:
		// Moved before; only the deletion of the old ones is left.
		return existing, nil
	case !apierrors.IsNotFound(err):
		return nil, fmt.Errorf("get SwitchConfig %s: %w", key, err)
	}
	secret := &corev1.Secret{}
	switch err := r.reader().Get(ctx, client.ObjectKeyFromObject(old), secret); {
	case err == nil && switchSecretOwned(secret, sw):
		if err := r.writeSecret(ctx, sw, secret.Data, recordedSecretRevision(secret), true); err != nil {
			return nil, err
		}
	case client.IgnoreNotFound(err) != nil:
		return nil, fmt.Errorf("get switch Secret: %w", err)
	}
	next := r.desiredSwitchConfig(sw, *old.Spec.DeepCopy())
	setMLAGAnnotation(next, old.Annotations[switchConfigMLAGAnnotation])
	if driver := reportedDriver(old); len(driver.Capabilities) > 0 || len(driver.SupportedSchemaVersions) > 0 {
		data, err := json.Marshal(driver)
		if err != nil {
			return nil, err
		}
		if next.Annotations == nil {
			next.Annotations = map[string]string{}
		}
		next.Annotations[switchDriverAnnotation] = string(data)
	}
	// Created with the pause: the switchlet of the new generation may start what
	// it finds before a later write could add it.
	pause, err := r.livePauseMark(ctx, sw)
	if err != nil {
		return nil, err
	}
	pause.annotate(next)
	if err := r.Create(ctx, next); err != nil {
		return nil, fmt.Errorf("create SwitchConfig %s: %w", key, err)
	}
	return next, nil
}

// deleteSwitchObjects deletes old and the Secret, SwitchCommand and Lease of its
// name that this Switch controls. Each delete is conditional on the object that
// was checked.
func (r *SwitchConfigReconciler) deleteSwitchObjects(ctx context.Context, sw *api.Switch, old *api.SwitchConfig) error {
	for _, obj := range []client.Object{&corev1.Secret{}, &api.SwitchCommand{}, &coordinationv1.Lease{}, &api.SwitchConfig{}} {
		if err := r.reader().Get(ctx, client.ObjectKeyFromObject(old), obj); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return fmt.Errorf("get %T %s/%s of an earlier provisioning generation: %w", obj, old.Namespace, old.Name, err)
		}
		if ref := controllingSwitch(obj); ref == nil || ref.UID != sw.UID {
			logf.FromContext(ctx).Info("Not deleting an object under a name of an earlier provisioning generation: the Switch does not control it",
				"kind", fmt.Sprintf("%T", obj), "name", old.Name)
			continue
		}
		uid := obj.GetUID()
		if err := r.Delete(ctx, obj, client.Preconditions{UID: &uid}); client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("delete %T %s/%s of an earlier provisioning generation: %w", obj, old.Namespace, old.Name, err)
		}
	}
	return nil
}
