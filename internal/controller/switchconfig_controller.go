// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"time"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	crcontroller "sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// Condition types the compiler writes onto source objects. Compiled is also
// written onto the Switch.
const (
	ConditionCompiled = "Compiled"
	ConditionApplied  = "Applied"
)

const (
	appliedReasonApplied     = "Applied"
	appliedReasonPending     = "Pending"
	appliedReasonRolledBack  = api.SwitchConfigReasonRolledBack
	appliedReasonNotCompiled = "NotCompiled"
	// appliedReasonNotSupported: the switchlet is too old for the object.
	appliedReasonNotSupported = "NotSupportedBySwitchlet"

	compiledReasonNamespaceMissing = "NamespaceMissing"
	compiledReasonSecretConflict   = "SecretConflict"
	// compiledReasonObjectNameConflict: another Switch uses the name of this
	// switch's SwitchConfig, so nothing is written.
	compiledReasonObjectNameConflict = "ObjectNameConflict"

	switchConfigResync = 10 * time.Minute
	// switchConfigSecretResync bounds how long a rotated referenced Secret
	// value takes to reach the per-switch Secret. Secrets are read uncached
	// with get only, so they are polled, not watched, at the interval of the
	// HostReconciler that sends the same values to the switchlet.
	switchConfigSecretResync = 30 * time.Second
	// switchConfigSecretReadTimeout bounds one read of a referenced Secret.
	switchConfigSecretReadTimeout = 10 * time.Second
)

// resyncAfter polls referenced Secrets of switches that use any.
func resyncAfter(result compileResult) time.Duration {
	if len(result.Secret) > 0 {
		return switchConfigSecretResync
	}
	for _, o := range result.Outcomes {
		if o.Reason == compiledReasonSecretUnavailable || o.Reason == compiledReasonSecretReadFailed {
			return switchConfigSecretResync
		}
	}
	return switchConfigResync
}

var switchConfigSizeBytes = prometheus.NewGaugeVec(prometheus.GaugeOpts{
	Name: "sonic_switchconfig_compiled_size_bytes",
	Help: "Serialized size in bytes of the SwitchConfig compiled for a switch, including compilations rejected for exceeding the size budget.",
}, []string{"switch"})

func init() {
	metrics.Registry.MustRegister(switchConfigSizeBytes)
}

// compileSourceKinds lists every device kind the compiler reads.
var compileSourceKinds = func() []string {
	kinds := []string{"Port", compileKindVLAN, compileKindManagement, compileKindSystem}
	for _, k := range compileOrder {
		if _, _, err := networkObjects(k); err == nil && k != "Port" {
			kinds = append(kinds, k)
		}
	}
	return kinds
}()

func compileObjects(kind string) (client.Object, client.ObjectList) {
	switch kind {
	case compileKindVLAN:
		return &api.SwitchVLAN{}, &api.SwitchVLANList{}
	case compileKindManagement:
		return &api.SwitchManagement{}, &api.SwitchManagementList{}
	case compileKindSystem:
		return &api.SwitchSystem{}, &api.SwitchSystemList{}
	}
	obj, list, err := networkObjects(kind)
	if err != nil {
		panic(err)
	}
	return obj, list
}

// mlagSwitches maps a SwitchMLAG to both switches of its pair.
func mlagSwitches(_ context.Context, obj client.Object) []reconcile.Request {
	var out []reconcile.Request
	if mlag, ok := obj.(*api.SwitchMLAG); ok {
		for _, name := range []string{mlag.Spec.SwitchRef.Name, mlag.Spec.PeerSwitchRef.Name} {
			if name != "" {
				out = append(out, reconcile.Request{NamespacedName: client.ObjectKey{Name: name}})
			}
		}
	}
	return out
}

// compileSourceSwitch returns the name of the switch a source object targets.
func compileSourceSwitch(obj client.Object) string {
	switch o := obj.(type) {
	case *api.SwitchInterface:
		if o.Spec.SwitchRef == nil {
			return ""
		}
		return o.Spec.SwitchRef.Name
	case *api.SwitchVLAN:
		return o.Spec.SwitchRef.Name
	case *api.SwitchManagement:
		return o.Spec.SwitchRef.Name
	case *api.SwitchSystem:
		return o.Spec.SwitchRef.Name
	}
	_, _, common := networkFields(obj)
	return common.SwitchRef.Name
}

func compileSourceConditions(obj client.Object) *[]metav1.Condition {
	switch o := obj.(type) {
	case *api.SwitchInterface:
		return &o.Status.Conditions
	case *api.SwitchVLAN:
		return &o.Status.Conditions
	case *api.SwitchManagement:
		return &o.Status.Conditions
	case *api.SwitchSystem:
		return &o.Status.Conditions
	case *api.Switch:
		return &o.Status.Conditions
	}
	_, status, _ := networkFields(obj)
	return &status.Conditions
}

// selectSchemaVersion picks the newest schema version that both the compiler
// and the switch support. A switch that has not reported any version yet is
// assumed to support only version 1, the baseline every SwitchConfig consumer
// understands.
func selectSchemaVersion(supported []int32) (int32, bool) {
	if len(supported) == 0 {
		return 1, true
	}
	var best int32
	for _, v := range supported {
		if v <= api.SwitchConfigSchemaVersion && v > best {
			best = v
		}
	}
	return best, best > 0
}

// SwitchConfigReconciler compiles the device objects of each Switch into the
// switch's SwitchConfig and Secret in the sonic-switches namespace, and
// reports Compiled and Applied conditions back onto every source object.
// The switchlet of each switch applies its SwitchConfig; the manager never
// connects to a switch.
type SwitchConfigReconciler struct {
	client.Client
	// APIReader reads Secrets without caching them in the manager.
	APIReader client.Reader
	// Namespace holds the SwitchConfigs and per-switch Secrets. Defaults to
	// sonic-switches.
	Namespace string
	// SizeBudget is the largest serialized SwitchConfig the compiler writes.
	// Defaults to api.SwitchConfigSizeBudget.
	SizeBudget int
	// WatchSubnets recompiles the switches of a Subnet's SwitchVLANVNIs when
	// the Subnet's allocation changes or the Subnet goes, because a
	// mappingSelector selects only mappings that the Subnet's status verifies
	// (verifySubnetMapping). Set it only when the Subnet CRD is installed.
	WatchSubnets bool
	// StagedRollout holds back a new SwitchConfig revision of a switch whose
	// Fabric has spec.rollout until the FabricRolloutReconciler releases the
	// switch's batch. Without it, or for switches outside such a Fabric, the
	// compiler writes every revision at once.
	StagedRollout bool
	// SecretReadTimeout bounds one read of a referenced Secret. Defaults to
	// switchConfigSecretReadTimeout.
	SecretReadTimeout time.Duration
}

// The compiler writes SwitchConfigs and Secrets only in sonic-switches. Those
// verbs are granted there and nothing wider, by the Role in config/switchconfig.
// It is not generated from markers because the namespace transformer of
// config/default would move a generated Role out of sonic-switches.
// Referenced Secrets are read with the cluster-wide get that the
// HostReconciler already holds.
// +kubebuilder:rbac:groups=sonic.k8c.io,resources=switchconfigs,verbs=get;list;watch
// +kubebuilder:rbac:groups=sonic.k8c.io,resources=switches,verbs=get;list;watch
// +kubebuilder:rbac:groups=sonic.k8c.io,resources=switches/status,verbs=get;update;patch
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get
// +kubebuilder:rbac:groups=sonic.k8c.io,resources=switchinterfaces;switchvlans;switchmanagements;switchsystems,verbs=get;list;watch
// +kubebuilder:rbac:groups=sonic.k8c.io,resources=switchinterfaces/status;switchvlans/status;switchmanagements/status;switchsystems/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=sonic.k8c.io,resources=switchportchannels;switchvrfs;switchl3interfaces;switchstaticroutes;switchbgps;switchbgppeers;switchdhcprelays,verbs=get;list;watch
// +kubebuilder:rbac:groups=sonic.k8c.io,resources=switchportchannels/status;switchvrfs/status;switchl3interfaces/status;switchstaticroutes/status;switchbgps/status;switchbgppeers/status;switchdhcprelays/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=sonic.k8c.io,resources=switchbufferpools;switchbufferprofiles;switchbufferpgs;switchbufferqueues;switchaclpolicies;switchaclbindings;switchqosmaps;switchschedulers;switchqosbindings,verbs=get;list;watch
// +kubebuilder:rbac:groups=sonic.k8c.io,resources=switchbufferpools/status;switchbufferprofiles/status;switchbufferpgs/status;switchbufferqueues/status;switchaclpolicies/status;switchaclbindings/status;switchqosmaps/status;switchschedulers/status;switchqosbindings/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=sonic.k8c.io,resources=switchmlags;switchvxlantunnels;switchvlanvnis;switchevpnpeers;switchevpns,verbs=get;list;watch
// +kubebuilder:rbac:groups=sonic.k8c.io,resources=switchmlags/status;switchvxlantunnels/status;switchvlanvnis/status;switchevpnpeers/status;switchevpns/status,verbs=get;update;patch

func (r *SwitchConfigReconciler) namespace() string {
	if r.Namespace == "" {
		return api.SwitchConfigNamespace
	}
	return r.Namespace
}

func (r *SwitchConfigReconciler) budget() int {
	if r.SizeBudget <= 0 {
		return api.SwitchConfigSizeBudget
	}
	return r.SizeBudget
}

func (r *SwitchConfigReconciler) secretReadTimeout() time.Duration {
	if r.SecretReadTimeout <= 0 {
		return switchConfigSecretReadTimeout
	}
	return r.SecretReadTimeout
}

func (r *SwitchConfigReconciler) reader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

// secretNotWritten reports why the values Secret could not be written before
// the SwitchConfig that refers to it.
func (r *SwitchConfigReconciler) secretNotWritten(ctx context.Context, sw *api.Switch, sources []compileSource, result compileResult, current *api.SwitchConfig, err error) (ctrl.Result, error) {
	if apierrors.IsNotFound(err) {
		// The namespace is a deployment prerequisite; wait for it quietly.
		res, rerr := r.reject(ctx, sw, sources, result, current, compiledReasonNamespaceMissing,
			fmt.Sprintf("namespace %s does not exist", r.namespace()))
		res.RequeueAfter = time.Minute
		return res, rerr
	}
	if errors.Is(err, errSwitchSecretForeign) {
		return r.reject(ctx, sw, sources, result, current, compiledReasonSecretConflict,
			fmt.Sprintf("Secret %s/%s exists and is not controlled by Switch %s; the compiler does not take it over", r.namespace(), sw.ObjectName(), sw.Name))
	}
	return ctrl.Result{}, err
}

func (r *SwitchConfigReconciler) Reconcile(ctx context.Context, req ctrl.Request) (_ ctrl.Result, retErr error) {
	sw := &api.Switch{}
	if err := r.Get(ctx, client.ObjectKey{Name: req.Name}, sw); err != nil {
		if apierrors.IsNotFound(err) {
			// The SwitchConfig and Secret are garbage collected with the Switch.
			switchConfigSizeBytes.DeleteLabelValues(req.Name)
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !sw.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}
	sources, err := r.listSources(ctx, sw.Name)
	if err != nil {
		return ctrl.Result{}, err
	}
	if err := r.clearRollout(ctx, sw); err != nil {
		return ctrl.Result{}, err
	}
	current, exists, err := r.currentSwitchConfig(ctx, sw, sources)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !exists || controlledByOtherSwitch(current, sw) {
		holder, err := switchObjectHolder(ctx, r.reader(), r.namespace(), sw)
		if err != nil {
			return ctrl.Result{}, err
		}
		if holder != "" {
			return r.objectNameTaken(ctx, sw, sources, holder)
		}
	}
	// The objects of earlier provisioning generations, which are left when the
	// name changed or a move was interrupted.
	moved, left, err := r.moveSwitchObjects(ctx, sw)
	defer func() { retErr = errors.Join(retErr, left) }()
	if errors.Is(err, errSwitchSecretForeign) {
		return r.secretNotWritten(ctx, sw, sources, compileSwitchConfig(1, sources, r.resolveSecret(ctx)), &api.SwitchConfig{}, err)
	}
	if err != nil {
		return ctrl.Result{}, err
	}
	if moved != nil {
		current, exists = moved, true
	}

	sources = append(sources, baseConfigurationSource(sw, current)...)
	markPeerBFD(sources, current)

	// Before anything can end this pass: the switchlet enforces the pause.
	pause, err := r.carryPause(ctx, sw, current, exists)
	if err != nil {
		return ctrl.Result{}, err
	}

	version, supported := selectSchemaVersion(reportedDriver(current).SupportedSchemaVersions)
	if !supported {
		version = 1
	}
	result := compileSwitchConfig(version, sources, r.resolveSecret(ctx))
	if why := unreadableSecret(result); why != "" {
		return ctrl.Result{}, r.secretNotRead(ctx, sw, sources, result, current, exists, why)
	}
	secretRevision, err := r.secretRevisions(ctx, sw, current, result.Secret)
	if err != nil {
		return ctrl.Result{}, err
	}
	result.Spec.SecretRevision = secretRevision.spec
	mlag, err := r.releaseMLAG(ctx, sw, sources, current, &result)
	if err != nil {
		return ctrl.Result{}, err
	}
	desired := r.desiredSwitchConfig(sw, result.Spec)
	mlag.annotate(desired)
	size, err := encodedSize(desired)
	if err != nil {
		return ctrl.Result{}, err
	}
	switchConfigSizeBytes.WithLabelValues(sw.Name).Set(float64(size))
	pause.annotate(desired)

	if reason, message := r.unwritable(current, desired, supported, size); reason != "" {
		return r.reject(ctx, sw, sources, result, current, reason, message)
	}

	fabric, held, err := r.rolloutDecision(ctx, sw, current, exists, desired)
	if err != nil {
		return ctrl.Result{}, err
	}
	// The rollout compares this with the digest of the current inputs: a
	// switch whose Switch records another one is not compiled yet.
	inputs := compileInputs(version, sources)
	if held != "" {
		return r.holdBack(ctx, sw, sources, result, fabric, held, inputs, current)
	}
	if paused, err := r.pauseHolds(ctx, sw, current, exists, desired); err != nil || paused != "" {
		if err != nil {
			return ctrl.Result{}, err
		}
		return r.pauseHold(ctx, sw, sources, result, fabric, inputs, current, exists, desired, paused)
	}

	// Values are added before the SwitchConfig that refers to them and
	// pruned only after it no longer does.
	if err := r.writeSecret(ctx, sw, result.Secret, secretRevision.values, true); err != nil {
		return r.secretNotWritten(ctx, sw, sources, result, current, err)
	}
	written, err := r.writeSwitchConfig(ctx, current, exists, desired)
	if err != nil {
		return ctrl.Result{}, err
	}
	if err := r.writeSecret(ctx, sw, result.Secret, secretRevision.values, false); err != nil {
		return ctrl.Result{}, err
	}
	// Recorded after the SwitchConfig is written: the rollout reads a
	// revision on the Switch as written.
	if err := r.recordRollout(ctx, sw, fabric, inputs, written); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: mlag.requeue(resyncAfter(result))}, errors.Join(
		r.setSwitchGenerations(ctx, sw, written),
		r.setSwitchCompiled(ctx, sw, metav1.ConditionTrue, compiledReasonCompiled,
			fmt.Sprintf("SwitchConfig %s/%s is %d bytes (budget %d)", written.Namespace, written.Name, size, r.budget())),
		r.reportSources(ctx, sw, sources, result, written))
}

func controlledByOtherSwitch(sc *api.SwitchConfig, sw *api.Switch) bool {
	ref := controllingSwitch(sc)
	return ref != nil && ref.Name != sw.Name
}

// objectNameTaken reports that nothing is written for sw because the Switch
// holder uses the name of its objects. Those of earlier generations stay as
// they are.
func (r *SwitchConfigReconciler) objectNameTaken(ctx context.Context, sw *api.Switch, sources []compileSource, holder string) (ctrl.Result, error) {
	res, err := r.reject(ctx, sw, sources, compileSwitchConfig(1, sources, r.resolveSecret(ctx)), &api.SwitchConfig{},
		compiledReasonObjectNameConflict, switchObjectConflictMessage(sw, r.namespace(), holder))
	res.RequeueAfter = time.Minute
	return res, err
}

// reportSources writes the Compiled and Applied conditions of every source
// object.
func (r *SwitchConfigReconciler) reportSources(ctx context.Context, sw *api.Switch, sources []compileSource, result compileResult, written *api.SwitchConfig) error {
	var errs []error
	objects := newSwitchletObjects(sw, written, &written.Spec, sources, result, "", "")
	for _, s := range sources {
		id := sourceID(s.Kind, s.Obj.GetName())
		outcome, ok := result.Outcomes[id]
		if !ok {
			errs = append(errs, r.clearPortConfiguration(ctx, s.Obj))
			continue
		}
		errs = append(errs, r.setSourceConditions(ctx, sw, s, outcome, compiledCondition(outcome), objects))
	}
	return errors.Join(errs...)
}

// unwritable returns the reason and message why a compiled SwitchConfig
// must not be written, or "" when it may be.
func (r *SwitchConfigReconciler) unwritable(current, desired *api.SwitchConfig, supported bool, size int) (string, string) {
	if !supported {
		return compiledReasonUnsupportedSchema,
			fmt.Sprintf("the switch supports schema versions %v; the compiler emits at most %d", reportedDriver(current).SupportedSchemaVersions, api.SwitchConfigSchemaVersion)
	}
	if err := checkSwitchConfigLimits(&desired.Spec); err != nil {
		return compiledReasonNotRepresentable, err.Error() + "; the previous SwitchConfig is kept"
	}
	if size > r.budget() {
		return compiledReasonTooLarge,
			fmt.Sprintf("compiled SwitchConfig is %d bytes, above the budget of %d bytes; the previous SwitchConfig is kept", size, r.budget())
	}
	return "", ""
}

// reject keeps the previous SwitchConfig and reports why on the Switch and on
// every object that would otherwise have been compiled. current is that
// previous SwitchConfig.
func (r *SwitchConfigReconciler) reject(ctx context.Context, sw *api.Switch, sources []compileSource, result compileResult, current *api.SwitchConfig, reason, message string) (ctrl.Result, error) {
	objects := newSwitchletObjects(sw, current, &result.Spec, sources, result, reason, message)
	errs := []error{r.resumeWithoutWrite(ctx, sw, current), r.setSwitchCompiled(ctx, sw, metav1.ConditionFalse, reason, message)}
	for _, s := range sources {
		outcome, ok := result.Outcomes[sourceID(s.Kind, s.Obj.GetName())]
		if !ok {
			continue
		}
		reported := outcome
		if outcome.Compiled {
			reported = compileOutcome{Reason: reason, Message: message}
		}
		if outcome.Reason == compiledReasonSecretReadFailed {
			// Held back like the others, not left out: the SwitchConfig
			// the switch has may include it.
			outcome.Compiled = true
		}
		errs = append(errs, r.setSourceConditions(ctx, sw, s, outcome, compiledCondition(reported), objects))
	}
	return ctrl.Result{RequeueAfter: resyncAfter(result)}, errors.Join(errs...)
}

func (r *SwitchConfigReconciler) listSources(ctx context.Context, switchName string) ([]compileSource, error) {
	var sources []compileSource
	for _, kind := range compileSourceKinds {
		_, list := compileObjects(kind)
		if err := r.List(ctx, list); err != nil {
			return nil, fmt.Errorf("list %s: %w", kind, err)
		}
		if err := meta.EachListItem(list, func(item runtime.Object) error {
			obj := item.(client.Object)
			if compileSourceSwitch(obj) == switchName {
				sources = append(sources, compileSource{Kind: kind, Obj: obj})
			}
			return nil
		}); err != nil {
			return nil, err
		}
	}
	if err := markSubnetProducts(ctx, r.reader(), switchName, sources); err != nil {
		return nil, err
	}
	return sources, nil
}

// markSubnetProducts sets SubnetProduct on the SwitchVLANVNIs of a switch
// whose EVPN objects have a mappingSelector, when the mapping is a verified
// Subnet product (verifySubnetMapping). The compiler and the staged rollout
// both call it, so that the compile inputs digest of both covers it.
func markSubnetProducts(ctx context.Context, reader client.Reader, switchName string, sources []compileSource) error {
	if !selectsMappings(sources) {
		return nil
	}
	for i := range sources {
		m, ok := sources[i].Obj.(*api.SwitchVLANVNI)
		if !ok {
			continue
		}
		verified, err := verifySubnetMapping(ctx, reader, switchName, m)
		if err != nil {
			return fmt.Errorf("verify SwitchVLANVNI %s: %w", m.Name, err)
		}
		sources[i].SubnetProduct = verified
	}
	return nil
}

// selectsMappings reports whether an EVPN object of the switch has a
// mappingSelector, so that its SwitchVLANVNIs need to be verified.
func selectsMappings(sources []compileSource) bool {
	for _, s := range sources {
		switch o := s.Obj.(type) {
		case *api.SwitchEVPN:
			if o.Spec.MappingSelector != nil {
				return true
			}
		case *api.SwitchEVPNPeer:
			if o.Spec.MappingSelector != nil {
				return true
			}
		}
	}
	return false
}

// resolveSecret reads referenced keys with the uncached reader. Errors are
// fixed strings and never carry Secret content. The resolver is for one
// reconcile: it reads every Secret once, with a time limit, because a
// compilation asks for the same Secret in each of its passes and a read that
// hangs blocks the only worker, and so every other switch.
func (r *SwitchConfigReconciler) resolveSecret(ctx context.Context) secretResolver {
	type read struct {
		secret *corev1.Secret
		err    error
	}
	reads := map[client.ObjectKey]read{}
	get := func(ref api.HostSecretKeyReference) (*corev1.Secret, error) {
		key := client.ObjectKey{Namespace: ref.Namespace, Name: ref.Name}
		if done, ok := reads[key]; ok {
			return done.secret, done.err
		}
		readCtx, cancel := context.WithTimeout(ctx, r.secretReadTimeout())
		defer cancel()
		secret := &corev1.Secret{}
		err := r.reader().Get(readCtx, key, secret)
		switch {
		case err == nil:
		case secretMissing(err):
			err = fmt.Errorf("secret reference could not be resolved")
		default:
			ctrl.LoggerFrom(ctx).Info("Referenced Secret cannot be read", "secret", key, "errorTypes", errorTypes(err))
			err = newSecretReadError(ref, err)
		}
		reads[key] = read{secret: secret, err: err}
		return secret, err
	}
	return func(ref api.HostSecretKeyReference) ([]byte, error) {
		if len(validation.IsDNS1123Label(ref.Namespace)) != 0 || len(validation.IsDNS1123Subdomain(ref.Name)) != 0 || len(validation.IsConfigMapKey(ref.Key)) != 0 {
			return nil, fmt.Errorf("invalid Secret reference")
		}
		secret, err := get(ref)
		if err != nil {
			return nil, err
		}
		value, ok := secret.Data[ref.Key]
		if !ok || len(value) == 0 || !secret.DeletionTimestamp.IsZero() {
			return nil, fmt.Errorf("secret key unavailable")
		}
		return value, nil
	}
}

func switchOwnerReference(sw *api.Switch) metav1.OwnerReference {
	return metav1.OwnerReference{APIVersion: api.GroupVersion.String(), Kind: "Switch", Name: sw.Name, UID: sw.UID, Controller: ptrTo(true)}
}

func (r *SwitchConfigReconciler) desiredSwitchConfig(sw *api.Switch, spec api.SwitchConfigSpec) *api.SwitchConfig {
	return &api.SwitchConfig{
		TypeMeta: metav1.TypeMeta{APIVersion: api.GroupVersion.String(), Kind: "SwitchConfig"},
		ObjectMeta: metav1.ObjectMeta{
			Name: sw.ObjectName(), Namespace: r.namespace(),
			Labels:          map[string]string{api.SwitchLabel: sw.Name},
			OwnerReferences: []metav1.OwnerReference{switchOwnerReference(sw)},
		},
		Spec: spec,
	}
}

// encodedSize is the size of the object as the compiler would write it.
func encodedSize(sc *api.SwitchConfig) (int, error) {
	data, err := json.Marshal(sc)
	return len(data), err
}

func specEqual(a, b *api.SwitchConfigSpec) bool {
	x, err1 := json.Marshal(a)
	y, err2 := json.Marshal(b)
	return err1 == nil && err2 == nil && bytes.Equal(x, y)
}

// writeSwitchConfig creates or updates the SwitchConfig only when its spec or
// owner differs, so an unchanged input never produces a new generation.
func (r *SwitchConfigReconciler) writeSwitchConfig(ctx context.Context, current *api.SwitchConfig, exists bool, desired *api.SwitchConfig) (*api.SwitchConfig, error) {
	if !exists {
		if err := r.Create(ctx, desired); err != nil {
			return nil, fmt.Errorf("create SwitchConfig: %w", err)
		}
		return desired, nil
	}
	if specEqual(&current.Spec, &desired.Spec) && reflect.DeepEqual(current.OwnerReferences, desired.OwnerReferences) &&
		current.Annotations[switchConfigMLAGAnnotation] == desired.Annotations[switchConfigMLAGAnnotation] && pauseMarkOf(current) == pauseMarkOf(desired) {
		return current, nil
	}
	updated := current.DeepCopy()
	updated.Spec = desired.Spec
	updated.OwnerReferences = desired.OwnerReferences
	if updated.Labels == nil {
		updated.Labels = map[string]string{}
	}
	maps.Copy(updated.Labels, desired.Labels)
	setMLAGAnnotation(updated, desired.Annotations[switchConfigMLAGAnnotation])
	pauseMarkOf(desired).annotate(updated)
	if err := r.Update(ctx, updated); err != nil {
		return nil, fmt.Errorf("update SwitchConfig: %w", err)
	}
	return updated, nil
}

// errSwitchSecretForeign reports a Secret of the switch's name that the
// compiler did not create.
var errSwitchSecretForeign = errors.New("switch Secret is not controlled by the Switch")

// switchSecretOwned reports whether an existing Secret was created by the
// compiler for this switch: its controller is a Switch of the same name. The
// UID may differ when the Switch was recreated before garbage collection, and
// writeSecret then moves the reference to the current Switch.
func switchSecretOwned(secret *corev1.Secret, sw *api.Switch) bool {
	ref := metav1.GetControllerOf(secret)
	if ref == nil || ref.Kind != "Switch" || ref.Name != sw.Name {
		return false
	}
	gv, err := schema.ParseGroupVersion(ref.APIVersion)
	return err == nil && gv.Group == api.GroupVersion.Group
}

// writeSecret maintains the switch's own Secret. With merge, keys that the
// current SwitchConfig may still reference are kept. revision is recorded in
// the same write (see secretRevisions). It never takes over a Secret that the
// compiler did not create.
func (r *SwitchConfigReconciler) writeSecret(ctx context.Context, sw *api.Switch, values map[string][]byte, revision int64, merge bool) error {
	current := &corev1.Secret{}
	key := client.ObjectKey{Namespace: r.namespace(), Name: sw.ObjectName()}
	if err := r.reader().Get(ctx, key, current); err != nil {
		if !apierrors.IsNotFound(err) {
			return fmt.Errorf("get switch Secret: %w", err)
		}
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace, Labels: map[string]string{api.SwitchLabel: sw.Name},
				OwnerReferences: []metav1.OwnerReference{switchOwnerReference(sw)}, Annotations: secretRevisionAnnotations(nil, revision)},
			Type: corev1.SecretTypeOpaque,
			Data: maps.Clone(values),
		}
		if err := r.Create(ctx, secret); err != nil {
			return fmt.Errorf("create switch Secret: %w", err)
		}
		return nil
	}
	if !switchSecretOwned(current, sw) {
		return errSwitchSecretForeign
	}
	data := map[string][]byte{}
	if merge {
		maps.Copy(data, current.Data)
	}
	maps.Copy(data, values)
	if maps.EqualFunc(data, current.Data, bytes.Equal) && reflect.DeepEqual(current.OwnerReferences, []metav1.OwnerReference{switchOwnerReference(sw)}) &&
		(revision <= 0 || recordedSecretRevision(current) == revision) {
		return nil
	}
	updated := current.DeepCopy()
	updated.Data = data
	updated.Annotations = secretRevisionAnnotations(updated.Annotations, revision)
	updated.OwnerReferences = []metav1.OwnerReference{switchOwnerReference(sw)}
	if err := r.Update(ctx, updated); err != nil {
		return fmt.Errorf("update switch Secret: %w", err)
	}
	return nil
}

// setSwitchGenerations mirrors the SwitchConfig generations onto the Switch,
// so that kubectl get switches shows convergence.
func (r *SwitchConfigReconciler) setSwitchGenerations(ctx context.Context, sw *api.Switch, sc *api.SwitchConfig) error {
	if sw.Status.SwitchConfigGeneration == sc.Generation && sw.Status.AppliedSwitchConfigGeneration == sc.Status.AppliedGeneration {
		return nil
	}
	original := sw.DeepCopy()
	sw.Status.SwitchConfigGeneration, sw.Status.AppliedSwitchConfigGeneration = sc.Generation, sc.Status.AppliedGeneration
	if err := r.Status().Patch(ctx, sw, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{})); err != nil {
		return fmt.Errorf("update Switch SwitchConfig generations: %w", err)
	}
	return nil
}

func (r *SwitchConfigReconciler) setSwitchCompiled(ctx context.Context, sw *api.Switch, status metav1.ConditionStatus, reason, message string) error {
	original := sw.DeepCopy()
	meta.SetStatusCondition(&sw.Status.Conditions, metav1.Condition{Type: ConditionCompiled, Status: status, Reason: reason, Message: message, ObservedGeneration: sw.Generation})
	if reflect.DeepEqual(original.Status, sw.Status) {
		return nil
	}
	if err := r.Status().Patch(ctx, sw, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{})); err != nil {
		return fmt.Errorf("update Switch Compiled condition: %w", err)
	}
	return nil
}

func compiledCondition(o compileOutcome) metav1.Condition {
	status := metav1.ConditionFalse
	if o.Compiled {
		status = metav1.ConditionTrue
	}
	return metav1.Condition{Type: ConditionCompiled, Status: status, Reason: o.Reason, Message: o.Message}
}

// appliedCondition derives Applied from the SwitchConfig status: an object
// compiled into the current generation is applied once that generation is.
func appliedCondition(o compileOutcome, sc *api.SwitchConfig) *metav1.Condition {
	c := &metav1.Condition{Type: ConditionApplied}
	switch {
	case !o.Compiled && !o.Kept:
		c.Status, c.Reason, c.Message = metav1.ConditionFalse, appliedReasonNotCompiled, "The object is not part of the switch's SwitchConfig"
	case sc.Generation > 0 && sc.Status.FailedGeneration == sc.Generation:
		c.Status, c.Reason, c.Message = metav1.ConditionFalse, appliedReasonRolledBack, "The switch rolled back the SwitchConfig generation that includes this object"
	case sc.Generation > 0 && sc.Status.AppliedGeneration >= sc.Generation:
		c.Status, c.Reason, c.Message = metav1.ConditionTrue, appliedReasonApplied, "The switch applied the SwitchConfig generation that includes this object"
	default:
		c.Status, c.Reason, c.Message = metav1.ConditionUnknown, appliedReasonPending, "Waiting for the switch to apply the SwitchConfig generation that includes this object"
	}
	return c
}

// setSourceConditions writes the conditions of one source object of sw.
// Applied and Ready follow from objects. The status is patched only when
// something changed.
func (r *SwitchConfigReconciler) setSourceConditions(ctx context.Context, sw *api.Switch, s compileSource, outcome compileOutcome, compiled metav1.Condition, objects *switchletObjects) error {
	obj := s.Obj
	original := obj.DeepCopyObject().(client.Object)
	conditions := compileSourceConditions(obj)
	applied := objects.applied(s, outcome)
	objects.setStatus(s, outcome, applied)
	compiled.ObservedGeneration = obj.GetGeneration()
	meta.SetStatusCondition(conditions, compiled)
	if applied != nil {
		applied.ObservedGeneration = obj.GetGeneration()
		meta.SetStatusCondition(conditions, *applied)
	}
	if v, ok := obj.(*api.SwitchVLAN); ok {
		sc := &api.SwitchConfig{}
		if err := r.Get(ctx, client.ObjectKey{Namespace: r.namespace(), Name: sw.ObjectName()}, sc); err != nil {
			if !apierrors.IsNotFound(err) {
				return fmt.Errorf("read SwitchConfig: %w", err)
			}
			sc = nil
		}
		setVLANDowngraded(v, sw, sc)
		setVLANHeld(v, outcome, compiled, objects)
	}
	if equality.Semantic.DeepEqual(original, obj) {
		return nil
	}
	if err := r.Status().Patch(ctx, obj, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{})); err != nil {
		return client.IgnoreNotFound(fmt.Errorf("update %T %s conditions: %w", obj, obj.GetName(), err))
	}
	return nil
}

// mappingSelectionChanged passes SwitchVLANVNI updates that change what a
// mappingSelector selects without a new generation: labels and owner
// references (see verifySubnetMapping).
var mappingSelectionChanged = predicate.Funcs{
	UpdateFunc: func(e event.UpdateEvent) bool {
		return !maps.Equal(e.ObjectOld.GetLabels(), e.ObjectNew.GetLabels()) ||
			!reflect.DeepEqual(e.ObjectOld.GetOwnerReferences(), e.ObjectNew.GetOwnerReferences())
	},
}

// subnetAllocationChanged passes Subnet updates that change what
// verifySubnetMapping compares a mapping with.
var subnetAllocationChanged = predicate.Funcs{
	UpdateFunc: func(e event.UpdateEvent) bool {
		o, ok1 := e.ObjectOld.(*api.Subnet)
		n, ok2 := e.ObjectNew.(*api.Subnet)
		return !ok1 || !ok2 || o.Status.VLANID != n.Status.VLANID || o.Status.VNI != n.Status.VNI || o.Status.RouteTarget != n.Status.RouteTarget ||
			!slices.Equal(o.Status.Switches, n.Status.Switches) || !o.DeletionTimestamp.Equal(n.DeletionTimestamp) ||
			!slices.Equal(o.Status.DeviceObjects, n.Status.DeviceObjects)
	},
}

// subnetMappingSwitches maps a Subnet to the switches of the SwitchVLANVNIs
// whose controller reference names it.
func (r *SwitchConfigReconciler) subnetMappingSwitches(ctx context.Context, obj client.Object) []reconcile.Request {
	list := &api.SwitchVLANVNIList{}
	if err := r.List(ctx, list); err != nil {
		return nil
	}
	seen := map[string]bool{}
	var reqs []reconcile.Request
	for i := range list.Items {
		m := &list.Items[i]
		ref := metav1.GetControllerOf(m)
		if ref == nil || ref.Kind != intentKindSubnet || ref.Name != obj.GetName() || seen[m.Spec.SwitchRef.Name] {
			continue
		}
		seen[m.Spec.SwitchRef.Name] = true
		reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKey{Name: m.Spec.SwitchRef.Name}})
	}
	return reqs
}

func (r *SwitchConfigReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.APIReader == nil {
		r.APIReader = mgr.GetAPIReader()
	}
	toSwitch := handler.EnqueueRequestsFromMapFunc(func(_ context.Context, obj client.Object) []reconcile.Request {
		if name := compileSourceSwitch(obj); name != "" {
			return []reconcile.Request{{NamespacedName: client.ObjectKey{Name: name}}}
		}
		return nil
	})
	sourceChangedPredicate := predicate.Or(predicate.GenerationChangedPredicate{}, predicate.AnnotationChangedPredicate{}, predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			return !e.ObjectOld.GetDeletionTimestamp().Equal(e.ObjectNew.GetDeletionTimestamp())
		},
	})
	switchPredicate := predicate.Or(predicate.GenerationChangedPredicate{}, switchletConnectionChanged)
	if r.StagedRollout {
		// A switch joins or leaves a Fabric through its label.
		switchPredicate = predicate.Or(switchPredicate, predicate.LabelChangedPredicate{})
	}
	b := ctrl.NewControllerManagedBy(mgr).Named("switchconfig").
		WithOptions(crcontroller.Options{RateLimiter: switchConfigRateLimiter()}).
		For(&api.Switch{}, builder.WithPredicates(switchPredicate)).
		Watches(&api.SwitchConfig{}, handler.EnqueueRequestsFromMapFunc(func(_ context.Context, obj client.Object) []reconcile.Request {
			if obj.GetNamespace() != r.namespace() {
				return nil
			}
			return []reconcile.Request{switchObjectRequest(obj)}
		}), builder.WithPredicates(switchConfigNotOnlyFacts))
	b = r.watchMLAGPeers(b)
	if r.StagedRollout {
		b = b.Watches(&api.Fabric{}, r.enqueueFabricSwitches())
	}
	for _, kind := range compileSourceKinds {
		obj, _ := compileObjects(kind)
		if kind == "MLAG" {
			// The other side of the pair waits for this object too.
			b = b.Watches(obj, handler.EnqueueRequestsFromMapFunc(mlagSwitches), builder.WithPredicates(sourceChangedPredicate))
			continue
		}
		if kind == "VLANVNI" {
			// A mappingSelector reads labels and owner references too.
			b = b.Watches(obj, toSwitch, builder.WithPredicates(predicate.Or(sourceChangedPredicate, mappingSelectionChanged)))
			continue
		}
		b = b.Watches(obj, toSwitch, builder.WithPredicates(sourceChangedPredicate))
	}
	if r.WatchSubnets {
		b = b.Watches(&api.Subnet{}, handler.EnqueueRequestsFromMapFunc(r.subnetMappingSwitches), builder.WithPredicates(subnetAllocationChanged))
	}
	return b.Complete(r)
}
