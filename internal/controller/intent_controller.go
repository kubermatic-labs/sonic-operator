// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/netip"
	"sort"
	"strconv"
	"strings"
	"time"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	crcontroller "sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// Kinds of the intent layer, as they appear in owner references and in the
// sonic.k8c.io/intent label.
const (
	intentKindVPC        = "VPC"
	intentKindSubnet     = "Subnet"
	intentKindVPCPeering = "VPCPeering"
	intentKindExternal   = "External"
)

// Reasons of the intent conditions.
const (
	intentReasonCompiled            = "Compiled"
	intentReasonApplied             = "Applied"
	intentReasonPending             = "Pending"
	intentReasonDeviceNotCompiled   = "DeviceObjectNotCompiled"
	intentReasonDeviceNotApplied    = "DeviceObjectNotApplied"
	intentReasonNotCompiled         = "NotCompiled"
	intentReasonNoSwitches          = "NoSwitches"
	intentReasonDependencyMissing   = compiledReasonDependencyMissing
	intentReasonConflict            = compiledReasonConflict
	intentReasonInvalid             = compiledReasonInvalid
	intentReasonNotRepresentable    = compiledReasonNotRepresentable
	intentReasonAllocationExhausted = "AllocationExhausted"
)

// Defaults of the intent allocator.
const (
	defaultIntentVLANMin       = 1000
	defaultIntentVLANMax       = 2999
	defaultIntentVNIMin        = 100000
	defaultIntentVNIMax        = 199999
	defaultIntentRouteTargetAS = 65000
	intentVRFMax               = 999999
	// intentRetry re-checks intent objects that wait for something the
	// controllers do not watch, such as a foreign device object going away.
	intentRetry = time.Minute
)

// IntentCompiler turns the intent kinds VPC, Subnet, VPCPeering and External
// into device objects (SwitchVRF, SwitchVLAN, SwitchVLANVNI,
// SwitchL3Interface, SwitchBGP, SwitchBGPPeer), which the SwitchConfig
// compiler then compiles per switch. Produced objects are always in Manage
// policy and carry a controller reference to the intent object, so the
// garbage collector removes them with it. The compiler never changes or
// deletes a device object it did not create, and does not create one whose
// switch target a device object it did not create already claims.
//
// VLAN IDs, VNIs, route targets and VRF names are allocated once, written to
// the intent object's status before any device object refers to them, and
// never changed afterwards: they are stable across manager restarts. Each is
// the lowest free value of its range that no other intent object records
// and no device object outside the intent layer uses on any switch.
type IntentCompiler struct {
	client.Client
	// APIReader reads intent objects for allocation without the cache, so
	// that a value recorded a moment ago is never handed out twice.
	APIReader client.Reader
	// VLANMin and VLANMax bound the VLAN IDs allocated to Subnets.
	VLANMin, VLANMax uint32
	// VNIMin and VNIMax bound the VNIs allocated to Subnets.
	VNIMin, VNIMax uint32
	// RouteTargetASN is the two-octet ASN of the route targets allocated to
	// Subnets (<asn>:<vni>).
	RouteTargetASN uint32
}

// +kubebuilder:rbac:groups=sonic.k8c.io,resources=vpcs;subnets;vpcpeerings;externals,verbs=get;list;watch
// +kubebuilder:rbac:groups=sonic.k8c.io,resources=vpcs/status;subnets/status;vpcpeerings/status;externals/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=sonic.k8c.io,resources=vpcs/finalizers;subnets/finalizers;externals/finalizers,verbs=update
// +kubebuilder:rbac:groups=sonic.k8c.io,resources=switchvrfs;switchvlans;switchvlanvnis;switchl3interfaces;switchbgps;switchbgppeers,verbs=get;list;watch;create;update;delete
// +kubebuilder:rbac:groups=sonic.k8c.io,resources=switchvxlantunnels;switches,verbs=get;list;watch

func (c *IntentCompiler) reader() client.Reader {
	if c.APIReader != nil {
		return c.APIReader
	}
	return c.Client
}

func (c *IntentCompiler) defaults() {
	if c.VLANMin == 0 && c.VLANMax == 0 {
		c.VLANMin, c.VLANMax = defaultIntentVLANMin, defaultIntentVLANMax
	}
	if c.VNIMin == 0 && c.VNIMax == 0 {
		c.VNIMin, c.VNIMax = defaultIntentVNIMin, defaultIntentVNIMax
	}
	if c.RouteTargetASN == 0 {
		c.RouteTargetASN = defaultIntentRouteTargetAS
	}
}

// Validate checks the allocator ranges.
func (c *IntentCompiler) Validate() error {
	c.defaults()
	if c.VLANMin < 2 || c.VLANMax > 4094 || c.VLANMin > c.VLANMax {
		return fmt.Errorf("intent VLAN range %d-%d must be within 2-4094", c.VLANMin, c.VLANMax)
	}
	if c.VNIMin < 1 || c.VNIMax > 16777215 || c.VNIMin > c.VNIMax {
		return fmt.Errorf("intent VNI range %d-%d must be within 1-16777215", c.VNIMin, c.VNIMax)
	}
	if c.RouteTargetASN < 1 || c.RouteTargetASN > 65535 {
		return fmt.Errorf("intent route target ASN %d must be a two-octet ASN (1-65535)", c.RouteTargetASN)
	}
	return nil
}

// intentProblem is a reason the intent object, or part of it, could not be
// turned into device objects.
type intentProblem struct {
	reason, message string
}

// intentProduct is one device object an intent object should have.
type intentProduct struct {
	kind   string // compile kind, for example VLAN or VRF
	sw     string
	object client.Object
}

// intentOwner is the intent object whose products are being written.
type intentOwner struct {
	kind string
	obj  client.Object
}

func (o intentOwner) ref() metav1.OwnerReference {
	return metav1.OwnerReference{
		APIVersion: api.GroupVersion.String(), Kind: o.kind, Name: o.obj.GetName(), UID: o.obj.GetUID(),
		Controller: ptrTo(true), BlockOwnerDeletion: ptrTo(true),
	}
}

// intentControllerOf returns the intent kind and UID of the object's
// controller, or "" when its controller is not an intent object.
func intentControllerOf(obj client.Object) (string, types.UID) {
	ref := metav1.GetControllerOf(obj)
	if ref == nil {
		return "", ""
	}
	gv, err := schema.ParseGroupVersion(ref.APIVersion)
	if err != nil || gv.Group != api.GroupVersion.Group {
		return "", ""
	}
	switch ref.Kind {
	case intentKindVPC, intentKindSubnet, intentKindExternal:
		return ref.Kind, ref.UID
	}
	return "", ""
}

// intentObjectName builds a deterministic device object name: the parts
// joined with "-", for readability, and a hash of the parts, so that
// different parts never yield the same name ("a-b"+"c" and "a"+"b-c").
// Long names are shortened before the hash.
func intentObjectName(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "/")))
	suffix := "-" + hex.EncodeToString(sum[:])[:10]
	name := strings.Join(parts, "-")
	if limit := validation.DNS1123SubdomainMaxLength - len(suffix); len(name) > limit {
		name = strings.TrimRight(name[:limit], "-.")
	}
	return name + suffix
}

// intentLabelValue returns a valid label value for an intent object name.
func intentLabelValue(name string) string {
	if len(validation.IsValidLabelValue(name)) == 0 {
		return name
	}
	sum := sha256.Sum256([]byte(name))
	return "h-" + hex.EncodeToString(sum[:])[:32]
}

func (c *IntentCompiler) newProduct(owner intentOwner, kind, sw, name string) intentProduct {
	obj, _ := compileObjects(kind)
	obj.SetName(name)
	obj.SetLabels(map[string]string{api.IntentKindLabel: owner.kind, api.IntentNameLabel: intentLabelValue(owner.obj.GetName())})
	obj.SetOwnerReferences([]metav1.OwnerReference{owner.ref()})
	return intentProduct{kind: kind, sw: sw, object: obj}
}

func manageOn(sw string) api.NetworkResourceSpec {
	return api.NetworkResourceSpec{SwitchRef: api.NetworkSwitchReference{Name: sw}, ManagementPolicy: api.NetworkManagementPolicyManage}
}

// productTarget is the switch target a device object claims, in the form
// the SwitchConfig compiler uses for conflicting claims.
func productTarget(kind string, obj client.Object) (string, bool) {
	if v, ok := obj.(*api.SwitchVLAN); ok {
		return strconv.FormatUint(uint64(v.Spec.VLANID), 10), true
	}
	probe := obj.DeepCopyObject().(client.Object)
	if probe.GetUID() == "" {
		probe.SetUID("intent-probe")
	}
	_, target, err := networkDesired(kind, probe)
	if err != nil {
		return "", false
	}
	return target, true
}

// productDeviceKinds maps the compile kinds the intent layer produces to
// their API kinds.
var productDeviceKinds = map[string]string{
	"VRF": "SwitchVRF", compileKindVLAN: "SwitchVLAN", "VLANVNI": "SwitchVLANVNI",
	"L3Interface": "SwitchL3Interface", "BGP": "SwitchBGP", "BGPPeer": "SwitchBGPPeer",
}

// productDeviceKind is the API kind of a produced device object.
func productDeviceKind(kind string) string {
	if k, ok := productDeviceKinds[kind]; ok {
		return k
	}
	return kind
}

// setProductSpec copies the spec of src into dst, which are of the same
// device kind.
func setProductSpec(dst, src client.Object) {
	switch d := dst.(type) {
	case *api.SwitchVLAN:
		d.Spec = *src.(*api.SwitchVLAN).Spec.DeepCopy()
	case *api.SwitchVRF:
		d.Spec = *src.(*api.SwitchVRF).Spec.DeepCopy()
	case *api.SwitchVLANVNI:
		d.Spec = *src.(*api.SwitchVLANVNI).Spec.DeepCopy()
	case *api.SwitchL3Interface:
		d.Spec = *src.(*api.SwitchL3Interface).Spec.DeepCopy()
	case *api.SwitchBGP:
		d.Spec = *src.(*api.SwitchBGP).Spec.DeepCopy()
	case *api.SwitchBGPPeer:
		d.Spec = *src.(*api.SwitchBGPPeer).Spec.DeepCopy()
	default:
		panic(fmt.Sprintf("unsupported intent product %T", dst))
	}
}

// writeResult is the state of one written product.
type writeResult struct {
	product intentProduct
	current client.Object // nil when the product was not written
}

// writeProducts creates or updates the owner's device objects and deletes
// those it no longer needs. It never touches an object the owner does not
// control, and leaves out a product whose target a foreign device object
// claims on the same switch.
//
//nolint:gocyclo // One pass over desired, existing and foreign objects.
func (c *IntentCompiler) writeProducts(ctx context.Context, owner intentOwner, kinds []string, desired []intentProduct) ([]writeResult, []intentProblem, error) {
	var problems []intentProblem
	existing := map[string][]client.Object{}
	for _, kind := range kinds {
		_, list := compileObjects(kind)
		if err := c.List(ctx, list); err != nil {
			return nil, nil, fmt.Errorf("list %s: %w", kind, err)
		}
		if err := meta.EachListItem(list, func(item runtime.Object) error {
			existing[kind] = append(existing[kind], item.(client.Object))
			return nil
		}); err != nil {
			return nil, nil, err
		}
	}
	want := map[string]bool{}
	var results []writeResult
	for _, p := range desired {
		want[p.kind+"/"+p.object.GetName()] = true
		target, ok := productTarget(p.kind, p.object)
		if !ok {
			problems = append(problems, intentProblem{intentReasonInvalid, fmt.Sprintf("%s %s is not a valid device object", productDeviceKind(p.kind), p.object.GetName())})
			continue
		}
		var mine client.Object
		blocked := ""
		for _, obj := range existing[p.kind] {
			if obj.GetName() == p.object.GetName() {
				if _, uid := intentControllerOf(obj); uid != owner.obj.GetUID() {
					blocked = fmt.Sprintf("%s %s exists and was not created by %s %s; it is never adopted", productDeviceKind(p.kind), obj.GetName(), owner.kind, owner.obj.GetName())
				} else {
					mine = obj
				}
				continue
			}
			if compileSourceSwitch(obj) != p.sw {
				continue
			}
			if kind, _ := intentControllerOf(obj); kind != "" {
				// Intent objects never share a target: allocation and the
				// per-kind duplicate checks resolve that before writing.
				continue
			}
			if t, ok := productTarget(p.kind, obj); ok && t == target {
				blocked = fmt.Sprintf("%s %s already claims %s on switch %s; the intent layer does not override it", productDeviceKind(p.kind), obj.GetName(), target, p.sw)
			}
		}
		if blocked != "" {
			problems = append(problems, intentProblem{intentReasonConflict, blocked})
			if mine != nil {
				// Ours would make the SwitchConfig compiler drop both claims.
				if err := c.Delete(ctx, mine, client.Preconditions{UID: ptrTo(mine.GetUID())}); client.IgnoreNotFound(err) != nil {
					return nil, nil, fmt.Errorf("delete conflicting %s %s: %w", p.kind, mine.GetName(), err)
				}
			}
			results = append(results, writeResult{product: p})
			continue
		}
		if mine == nil {
			if err := c.Create(ctx, p.object); err != nil {
				return nil, nil, fmt.Errorf("create %s %s: %w", p.kind, p.object.GetName(), err)
			}
			results = append(results, writeResult{product: p, current: p.object})
			continue
		}
		if !mine.GetDeletionTimestamp().IsZero() {
			// Recreated once the old object is gone.
			problems = append(problems, intentProblem{intentReasonPending, fmt.Sprintf("%s %s is being deleted", productDeviceKind(p.kind), mine.GetName())})
			results = append(results, writeResult{product: p})
			continue
		}
		updated := mine.DeepCopyObject().(client.Object)
		// Only the spec, our labels and our controller reference are ours.
		// Finalizers, annotations and status that the per-kind reconcilers
		// keep on the object are left as they are.
		setProductSpec(updated, p.object)
		objLabels := updated.GetLabels()
		if objLabels == nil {
			objLabels = map[string]string{}
		}
		for k, v := range p.object.GetLabels() {
			objLabels[k] = v
		}
		updated.SetLabels(objLabels)
		if equality.Semantic.DeepEqual(updated, mine) {
			results = append(results, writeResult{product: p, current: mine})
			continue
		}
		if err := c.Update(ctx, updated); err != nil {
			return nil, nil, fmt.Errorf("update %s %s: %w", p.kind, mine.GetName(), err)
		}
		results = append(results, writeResult{product: p, current: updated})
	}
	for _, kind := range kinds {
		for _, obj := range existing[kind] {
			if _, uid := intentControllerOf(obj); uid != owner.obj.GetUID() || want[kind+"/"+obj.GetName()] || !obj.GetDeletionTimestamp().IsZero() {
				continue
			}
			if err := c.Delete(ctx, obj, client.Preconditions{UID: ptrTo(obj.GetUID())}); client.IgnoreNotFound(err) != nil {
				return nil, nil, fmt.Errorf("delete %s %s: %w", kind, obj.GetName(), err)
			}
		}
	}
	return results, problems, nil
}

// aggregate derives the intent object's Compiled and Applied conditions from
// its problems and the conditions of the device objects it produced.
func aggregate(generation int64, problems []intentProblem, results []writeResult) (metav1.Condition, metav1.Condition) {
	compiled := metav1.Condition{Type: api.IntentConditionCompiled, ObservedGeneration: generation}
	applied := metav1.Condition{Type: api.IntentConditionApplied, ObservedGeneration: generation}
	var notCompiled, compilePending, notApplied, applyPending []string
	for _, r := range results {
		label := productDeviceKind(r.product.kind) + " " + r.product.object.GetName()
		if r.current == nil {
			continue
		}
		conditions := *compileSourceConditions(r.current)
		cc := meta.FindStatusCondition(conditions, ConditionCompiled)
		switch {
		case cc == nil || cc.ObservedGeneration != r.current.GetGeneration():
			compilePending = append(compilePending, label)
		case cc.Status == metav1.ConditionFalse:
			notCompiled = append(notCompiled, label+": "+cc.Reason+": "+cc.Message)
		case cc.Status != metav1.ConditionTrue:
			compilePending = append(compilePending, label)
		}
		ac := meta.FindStatusCondition(conditions, ConditionApplied)
		switch {
		case ac == nil || ac.ObservedGeneration != r.current.GetGeneration() || ac.Status == metav1.ConditionUnknown:
			applyPending = append(applyPending, label)
		case ac.Status == metav1.ConditionFalse:
			notApplied = append(notApplied, label+": "+ac.Reason+": "+ac.Message)
		}
	}
	summary := func(items []string) string {
		sort.Strings(items)
		if len(items) > 5 {
			items = append(items[:5], fmt.Sprintf("and %d more", len(items)-5))
		}
		return strings.Join(items, "; ")
	}
	switch {
	case len(problems) > 0:
		reason := problems[0].reason
		messages := make([]string, 0, len(problems))
		for _, p := range problems {
			messages = append(messages, p.message)
		}
		compiled.Status, compiled.Reason, compiled.Message = metav1.ConditionFalse, reason, summary(messages)
		if reason == intentReasonPending {
			compiled.Status = metav1.ConditionUnknown
		}
	case len(notCompiled) > 0:
		compiled.Status, compiled.Reason, compiled.Message = metav1.ConditionFalse, intentReasonDeviceNotCompiled, summary(notCompiled)
	case len(results) == 0:
		compiled.Status, compiled.Reason, compiled.Message = metav1.ConditionFalse, intentReasonNoSwitches, "No switch is selected, so no device object is produced"
	case len(compilePending) > 0:
		compiled.Status, compiled.Reason, compiled.Message = metav1.ConditionUnknown, intentReasonPending, "Waiting for the SwitchConfig compiler: "+summary(compilePending)
	default:
		compiled.Status, compiled.Reason, compiled.Message = metav1.ConditionTrue, intentReasonCompiled, fmt.Sprintf("All %d device objects are compiled into their switches' SwitchConfig", len(results))
	}
	switch {
	case compiled.Status == metav1.ConditionFalse:
		applied.Status, applied.Reason, applied.Message = metav1.ConditionFalse, intentReasonNotCompiled, "Not all device objects are compiled"
	case len(notApplied) > 0:
		applied.Status, applied.Reason, applied.Message = metav1.ConditionFalse, intentReasonDeviceNotApplied, summary(notApplied)
	case compiled.Status != metav1.ConditionTrue || len(applyPending) > 0:
		applied.Status, applied.Reason, applied.Message = metav1.ConditionUnknown, intentReasonPending, "Waiting for the switches: "+summary(applyPending)
	default:
		applied.Status, applied.Reason, applied.Message = metav1.ConditionTrue, intentReasonApplied, fmt.Sprintf("All %d device objects are applied", len(results))
	}
	compiled.Message, applied.Message = truncateMessage(compiled.Message), truncateMessage(applied.Message)
	return compiled, applied
}

// intentStatus builds the shared status of an intent object.
func intentStatus(current api.IntentStatus, generation int64, switches []string, problems []intentProblem, results []writeResult) api.IntentStatus {
	status := api.IntentStatus{ObservedGeneration: generation, Conditions: append([]metav1.Condition(nil), current.Conditions...)}
	status.Switches = append([]string(nil), switches...)
	sort.Strings(status.Switches)
	for _, r := range results {
		if r.current != nil {
			status.DeviceObjects = append(status.DeviceObjects, api.IntentDeviceObject{Kind: productDeviceKind(r.product.kind), Name: r.current.GetName(), Switch: r.product.sw})
		}
	}
	sort.Slice(status.DeviceObjects, func(i, j int) bool {
		a, b := status.DeviceObjects[i], status.DeviceObjects[j]
		if a.Kind != b.Kind {
			return a.Kind < b.Kind
		}
		return a.Name < b.Name
	})
	compiled, applied := aggregate(generation, problems, results)
	meta.SetStatusCondition(&status.Conditions, compiled)
	meta.SetStatusCondition(&status.Conditions, applied)
	return status
}

// retryAfter requeues an intent object with problems that no watch resolves.
func retryAfter(problems []intentProblem) ctrl.Result {
	if len(problems) > 0 {
		return ctrl.Result{RequeueAfter: intentRetry}
	}
	return ctrl.Result{}
}

// selectedSwitches lists the live switches a VPC selects, in name order.
func (c *IntentCompiler) selectedSwitches(ctx context.Context, vpc *api.VPC) ([]string, error) {
	sel, err := metav1.LabelSelectorAsSelector(&vpc.Spec.SwitchSelector)
	if err != nil {
		return nil, err
	}
	if sel.Empty() {
		return nil, fmt.Errorf("switchSelector must not be empty")
	}
	list := &api.SwitchList{}
	if err := c.List(ctx, list, client.MatchingLabelsSelector{Selector: sel}); err != nil {
		return nil, err
	}
	var names []string
	for i := range list.Items {
		if list.Items[i].DeletionTimestamp.IsZero() {
			names = append(names, list.Items[i].Name)
		}
	}
	sort.Strings(names)
	return names, nil
}

// olderThan orders intent objects for duplicate resolution: the older one
// keeps a contested value.
func olderThan(a, b client.Object) bool {
	ta, tb := a.GetCreationTimestamp(), b.GetCreationTimestamp()
	if !ta.Equal(&tb) {
		return ta.Before(&tb)
	}
	return a.GetName() < b.GetName()
}

// foreignValues collects values that device objects outside the intent
// layer use on any switch.
type foreignValues struct {
	vlans, vnis map[uint32]bool
	rts         map[api.RouteIdentifier]bool
	vrfs        map[string]bool
}

func (c *IntentCompiler) foreignValues(ctx context.Context) (*foreignValues, error) {
	f := &foreignValues{vlans: map[uint32]bool{}, vnis: map[uint32]bool{}, rts: map[api.RouteIdentifier]bool{}, vrfs: map[string]bool{}}
	vlans := &api.SwitchVLANList{}
	if err := c.reader().List(ctx, vlans); err != nil {
		return nil, err
	}
	for i := range vlans.Items {
		if kind, _ := intentControllerOf(&vlans.Items[i]); kind == "" {
			f.vlans[vlans.Items[i].Spec.VLANID] = true
		}
	}
	vnis := &api.SwitchVLANVNIList{}
	if err := c.reader().List(ctx, vnis); err != nil {
		return nil, err
	}
	for i := range vnis.Items {
		m := &vnis.Items[i]
		if kind, _ := intentControllerOf(m); kind != "" {
			continue
		}
		f.vlans[m.Spec.VLANID], f.vnis[m.Spec.VNI] = true, true
		for _, rt := range append(append([]api.RouteIdentifier(nil), m.Spec.ImportRouteTargets...), m.Spec.ExportRouteTargets...) {
			f.rts[rt] = true
		}
	}
	vrfs := &api.SwitchVRFList{}
	if err := c.reader().List(ctx, vrfs); err != nil {
		return nil, err
	}
	for i := range vrfs.Items {
		if kind, _ := intentControllerOf(&vrfs.Items[i]); kind == "" {
			f.vrfs[vrfs.Items[i].Spec.Name] = true
		}
	}
	return f, nil
}

// ---------------------------------------------------------------------------
// VPC

// VPCReconciler compiles VPCs.
type VPCReconciler struct{ *IntentCompiler }

var vpcProductKinds = []string{"VRF"}

func (r *VPCReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	vpc := &api.VPC{}
	if err := r.Get(ctx, req.NamespacedName, vpc); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !vpc.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}
	owner := intentOwner{kind: intentKindVPC, obj: vpc}
	var problems []intentProblem
	if vpc.Status.VRF == "" {
		vrf, err := r.allocateVRF(ctx, vpc)
		if err != nil {
			return ctrl.Result{}, err
		}
		if vrf == "" {
			problems = append(problems, intentProblem{intentReasonAllocationExhausted, "no free VRF name"})
		} else {
			// Recorded before any device object refers to it.
			vpc.Status.VRF = vrf
			if err := r.Status().Update(ctx, vpc); err != nil {
				return ctrl.Result{}, fmt.Errorf("record VRF allocation: %w", err)
			}
		}
	}
	var desired []intentProduct
	switches, err := r.selectedSwitches(ctx, vpc)
	keep := false
	if err != nil {
		// An invalid selector leaves the running VPC as it is.
		problems = append(problems, intentProblem{intentReasonInvalid, err.Error()})
		keep = true
	}
	if dup, err := r.duplicateVRF(ctx, vpc); err != nil {
		return ctrl.Result{}, err
	} else if dup != "" {
		problems = append(problems, intentProblem{intentReasonConflict, fmt.Sprintf("VRF %s is also recorded by the older VPC %s", vpc.Status.VRF, dup)})
		switches = nil
	}
	if vpc.Status.VRF != "" {
		for _, sw := range switches {
			p := r.newProduct(owner, "VRF", sw, intentObjectName("vpc", vpc.Name, sw))
			p.object.(*api.SwitchVRF).Spec = api.SwitchVRFSpec{NetworkResourceSpec: manageOn(sw), Name: vpc.Status.VRF}
			desired = append(desired, p)
		}
	}
	var results []writeResult
	if keep {
		if results, err = r.currentProducts(ctx, owner, vpcProductKinds); err != nil {
			return ctrl.Result{}, err
		}
		switches = vpc.Status.Switches
	} else {
		var writeProblems []intentProblem
		if results, writeProblems, err = r.writeProducts(ctx, owner, vpcProductKinds, desired); err != nil {
			return ctrl.Result{}, err
		}
		problems = append(problems, writeProblems...)
	}
	status := vpc.Status.DeepCopy()
	status.IntentStatus = intentStatus(vpc.Status.IntentStatus, vpc.Generation, switches, problems, results)
	if !equality.Semantic.DeepEqual(status, &vpc.Status) {
		vpc.Status = *status
		if err := r.Status().Update(ctx, vpc); err != nil {
			return ctrl.Result{}, fmt.Errorf("update VPC status: %w", err)
		}
	}
	return retryAfter(problems), nil
}

func (r *VPCReconciler) allocateVRF(ctx context.Context, vpc *api.VPC) (string, error) {
	list := &api.VPCList{}
	if err := r.reader().List(ctx, list); err != nil {
		return "", err
	}
	used := map[string]bool{}
	for i := range list.Items {
		if list.Items[i].UID != vpc.UID && list.Items[i].Status.VRF != "" {
			used[list.Items[i].Status.VRF] = true
		}
	}
	foreign, err := r.foreignValues(ctx)
	if err != nil {
		return "", err
	}
	for i := 1; i <= intentVRFMax; i++ {
		name := "VrfVpc" + strconv.Itoa(i)
		if !used[name] && !foreign.vrfs[name] {
			return name, nil
		}
	}
	return "", nil
}

// duplicateVRF names an older VPC that records the same VRF, which can only
// happen when status was restored or edited.
func (r *VPCReconciler) duplicateVRF(ctx context.Context, vpc *api.VPC) (string, error) {
	if vpc.Status.VRF == "" {
		return "", nil
	}
	list := &api.VPCList{}
	if err := r.reader().List(ctx, list); err != nil {
		return "", err
	}
	for i := range list.Items {
		other := &list.Items[i]
		if other.UID != vpc.UID && other.Status.VRF == vpc.Status.VRF && olderThan(other, vpc) {
			return other.Name, nil
		}
	}
	return "", nil
}

// ---------------------------------------------------------------------------
// Subnet

// SubnetReconciler compiles Subnets.
type SubnetReconciler struct{ *IntentCompiler }

var subnetProductKinds = []string{compileKindVLAN, "VLANVNI", "L3Interface"}

//nolint:gocyclo // Allocation, dependencies and one product set per switch.
func (r *SubnetReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	subnet := &api.Subnet{}
	if err := r.Get(ctx, req.NamespacedName, subnet); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !subnet.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}
	owner := intentOwner{kind: intentKindSubnet, obj: subnet}
	var problems []intentProblem
	if subnet.Status.VLANID == 0 || subnet.Status.VNI == 0 || subnet.Status.RouteTarget == "" {
		vlan, vni, rt, err := r.allocate(ctx, subnet)
		if err != nil {
			return ctrl.Result{}, err
		}
		if vlan == 0 || vni == 0 {
			problems = append(problems, intentProblem{intentReasonAllocationExhausted, fmt.Sprintf("no free VLAN ID in %d-%d or VNI in %d-%d", r.VLANMin, r.VLANMax, r.VNIMin, r.VNIMax)})
		} else {
			// Recorded before any device object refers to them.
			subnet.Status.VLANID, subnet.Status.VNI, subnet.Status.RouteTarget = vlan, vni, rt
			if err := r.Status().Update(ctx, subnet); err != nil {
				return ctrl.Result{}, fmt.Errorf("record Subnet allocation: %w", err)
			}
		}
	}
	allocated := subnet.Status.VLANID != 0 && subnet.Status.VNI != 0 && subnet.Status.RouteTarget != ""
	if allocated {
		dup, err := r.duplicate(ctx, subnet)
		if err != nil {
			return ctrl.Result{}, err
		}
		if dup != "" {
			problems = append(problems, intentProblem{intentReasonConflict, dup})
			allocated = false
		}
	}

	var switches []string
	var desired []intentProduct
	vpc := &api.VPC{}
	keep := false // keep the current products unchanged
	if err := r.Get(ctx, client.ObjectKey{Name: subnet.Spec.VPC}, vpc); err != nil {
		if !apierrors.IsNotFound(err) {
			return ctrl.Result{}, err
		}
		problems = append(problems, intentProblem{intentReasonDependencyMissing, fmt.Sprintf("VPC %s does not exist", subnet.Spec.VPC)})
	} else if !vpc.DeletionTimestamp.IsZero() {
		problems = append(problems, intentProblem{intentReasonDependencyMissing, fmt.Sprintf("VPC %s is being deleted", subnet.Spec.VPC)})
	} else if vpc.Status.VRF == "" {
		problems = append(problems, intentProblem{intentReasonPending, fmt.Sprintf("VPC %s has no VRF yet", subnet.Spec.VPC)})
		keep = true
	} else if allocated {
		var err error
		switches, err = r.selectedSwitches(ctx, vpc)
		if err != nil {
			problems = append(problems, intentProblem{intentReasonDependencyMissing, fmt.Sprintf("VPC %s: %v", vpc.Name, err)})
			keep = true
		}
		gateway, length, gwErr := subnetGateway(subnet)
		if gwErr != nil {
			problems = append(problems, intentProblem{intentReasonInvalid, gwErr.Error()})
			keep = true
		}
		members, attachProblems := subnetMembers(subnet, switches)
		problems = append(problems, attachProblems...)
		tunnels, err := r.tunnels(ctx)
		if err != nil {
			return ctrl.Result{}, err
		}
		for _, sw := range switches {
			tunnel := tunnels[sw]
			if tunnel == nil {
				problems = append(problems, intentProblem{intentReasonDependencyMissing, fmt.Sprintf("switch %s has no single managed SwitchVXLANTunnel", sw)})
				continue
			}
			name := intentObjectName("subnet", subnet.Name, sw)
			vlan := r.newProduct(owner, compileKindVLAN, sw, name)
			vlan.object.(*api.SwitchVLAN).Spec = api.SwitchVLANSpec{
				SwitchRef: api.SwitchVLANReference{Name: sw}, VLANID: subnet.Status.VLANID,
				ManagementPolicy: api.VLANManagementPolicyManage, ReconcilePolicy: api.VLANReconcilePolicyAdditive,
				DeletionPolicy: api.VLANDeletionPolicyOrphan, Members: members[sw],
			}
			vni := r.newProduct(owner, "VLANVNI", sw, name)
			vni.object.(*api.SwitchVLANVNI).Spec = api.SwitchVLANVNISpec{
				NetworkResourceSpec: manageOn(sw), Tunnel: tunnel.Spec.Name, VLANID: subnet.Status.VLANID, VNI: subnet.Status.VNI,
				RouteDistinguisher: api.RouteIdentifier(fmt.Sprintf("%s:%d", tunnel.Spec.SourceAddress, subnet.Status.VLANID)),
				ImportRouteTargets: []api.RouteIdentifier{subnet.Status.RouteTarget}, ExportRouteTargets: []api.RouteIdentifier{subnet.Status.RouteTarget},
			}
			svi := r.newProduct(owner, "L3Interface", sw, name)
			svi.object.(*api.SwitchL3Interface).Spec = api.SwitchL3InterfaceSpec{
				NetworkResourceSpec: manageOn(sw), Name: "Vlan" + strconv.FormatUint(uint64(subnet.Status.VLANID), 10),
				VRF: api.NetworkVRFName(vpc.Status.VRF), Addresses: []api.NetworkInterfaceAddress{api.NetworkInterfaceAddress(fmt.Sprintf("%s/%d", gateway, length))},
			}
			desired = append(desired, vlan, vni, svi)
		}
	}
	var results []writeResult
	if keep {
		// A transient or invalid input leaves the running Subnet as it is.
		var err error
		results, err = r.currentProducts(ctx, owner, subnetProductKinds)
		if err != nil {
			return ctrl.Result{}, err
		}
		switches = subnet.Status.Switches
	} else {
		var writeProblems []intentProblem
		var err error
		results, writeProblems, err = r.writeProducts(ctx, owner, subnetProductKinds, desired)
		if err != nil {
			return ctrl.Result{}, err
		}
		problems = append(problems, writeProblems...)
	}
	status := subnet.Status.DeepCopy()
	status.IntentStatus = intentStatus(subnet.Status.IntentStatus, subnet.Generation, switches, problems, results)
	if !equality.Semantic.DeepEqual(status, &subnet.Status) {
		subnet.Status = *status
		if err := r.Status().Update(ctx, subnet); err != nil {
			return ctrl.Result{}, fmt.Errorf("update Subnet status: %w", err)
		}
	}
	return retryAfter(problems), nil
}

// currentProducts returns the owner's existing device objects unchanged.
func (c *IntentCompiler) currentProducts(ctx context.Context, owner intentOwner, kinds []string) ([]writeResult, error) {
	var results []writeResult
	for _, kind := range kinds {
		_, list := compileObjects(kind)
		if err := c.List(ctx, list); err != nil {
			return nil, err
		}
		if err := meta.EachListItem(list, func(item runtime.Object) error {
			obj := item.(client.Object)
			if _, uid := intentControllerOf(obj); uid == owner.obj.GetUID() {
				results = append(results, writeResult{product: intentProduct{kind: kind, sw: compileSourceSwitch(obj), object: obj}, current: obj})
			}
			return nil
		}); err != nil {
			return nil, err
		}
	}
	return results, nil
}

// subnetGateway returns the gateway address and prefix length.
func subnetGateway(subnet *api.Subnet) (netip.Addr, int, error) {
	prefix, err := netip.ParsePrefix(string(subnet.Spec.Prefix))
	if err != nil || prefix.Masked() != prefix {
		return netip.Addr{}, 0, fmt.Errorf("prefix %q is not a canonical network prefix", subnet.Spec.Prefix)
	}
	gateway := prefix.Addr().Next()
	if subnet.Spec.Gateway != "" {
		gateway, err = netip.ParseAddr(string(subnet.Spec.Gateway))
		if err != nil {
			return netip.Addr{}, 0, fmt.Errorf("gateway %q is not an IP address", subnet.Spec.Gateway)
		}
	}
	if !prefix.Contains(gateway) || gateway == prefix.Addr() {
		return netip.Addr{}, 0, fmt.Errorf("gateway %s is not a host address of %s", gateway, prefix)
	}
	return gateway, prefix.Bits(), nil
}

// subnetMembers groups the attachments per switch. Attachments to switches
// outside the VPC are reported and left out.
func subnetMembers(subnet *api.Subnet, switches []string) (map[string][]api.SwitchVLANMember, []intentProblem) {
	inVPC := map[string]bool{}
	for _, sw := range switches {
		inVPC[sw] = true
	}
	var problems []intentProblem
	members := map[string][]api.SwitchVLANMember{}
	seen := map[string]bool{}
	for _, a := range subnet.Spec.Attachments {
		key := a.Switch + "/" + a.InterfaceName
		switch {
		case seen[key]:
			problems = append(problems, intentProblem{intentReasonInvalid, fmt.Sprintf("attachment %s is listed twice", key)})
			continue
		case !inVPC[a.Switch]:
			problems = append(problems, intentProblem{intentReasonInvalid, fmt.Sprintf("attachment %s: switch %s is not selected by VPC %s", key, a.Switch, subnet.Spec.VPC)})
			continue
		}
		seen[key] = true
		mode := "untagged"
		if a.Tagged {
			mode = "tagged"
		}
		members[a.Switch] = append(members[a.Switch], api.SwitchVLANMember{InterfaceName: a.InterfaceName, TaggingMode: mode})
	}
	for sw := range members {
		sort.Slice(members[sw], func(i, j int) bool { return members[sw][i].InterfaceName < members[sw][j].InterfaceName })
	}
	return members, problems
}

// tunnels returns the single managed VXLAN tunnel of each switch.
func (c *IntentCompiler) tunnels(ctx context.Context) (map[string]*api.SwitchVXLANTunnel, error) {
	list := &api.SwitchVXLANTunnelList{}
	if err := c.List(ctx, list); err != nil {
		return nil, err
	}
	count := map[string]int{}
	out := map[string]*api.SwitchVXLANTunnel{}
	for i := range list.Items {
		t := &list.Items[i]
		if t.Spec.ManagementPolicy != api.NetworkManagementPolicyManage || !t.DeletionTimestamp.IsZero() {
			continue
		}
		count[t.Spec.SwitchRef.Name]++
		out[t.Spec.SwitchRef.Name] = t
	}
	for sw, n := range count {
		if n != 1 {
			delete(out, sw)
		}
	}
	return out, nil
}

// allocate returns the lowest free VLAN ID and the lowest free VNI whose
// route target is free too.
func (r *SubnetReconciler) allocate(ctx context.Context, subnet *api.Subnet) (uint32, uint32, api.RouteIdentifier, error) {
	list := &api.SubnetList{}
	if err := r.reader().List(ctx, list); err != nil {
		return 0, 0, "", err
	}
	usedVLAN, usedVNI, usedRT := map[uint32]bool{}, map[uint32]bool{}, map[api.RouteIdentifier]bool{}
	for i := range list.Items {
		s := &list.Items[i]
		if s.UID == subnet.UID {
			continue
		}
		usedVLAN[s.Status.VLANID], usedVNI[s.Status.VNI], usedRT[s.Status.RouteTarget] = true, true, true
	}
	foreign, err := r.foreignValues(ctx)
	if err != nil {
		return 0, 0, "", err
	}
	vlan := subnet.Status.VLANID
	if vlan == 0 {
		for v := r.VLANMin; v <= r.VLANMax; v++ {
			if !usedVLAN[v] && !foreign.vlans[v] {
				vlan = v
				break
			}
		}
	}
	vni, rt := subnet.Status.VNI, subnet.Status.RouteTarget
	if vni == 0 {
		for v := r.VNIMin; v <= r.VNIMax; v++ {
			candidate := api.RouteIdentifier(fmt.Sprintf("%d:%d", r.RouteTargetASN, v))
			if !usedVNI[v] && !foreign.vnis[v] && !usedRT[candidate] && !foreign.rts[candidate] {
				vni, rt = v, candidate
				break
			}
		}
	}
	if rt == "" && vni != 0 {
		rt = api.RouteIdentifier(fmt.Sprintf("%d:%d", r.RouteTargetASN, vni))
	}
	return vlan, vni, rt, nil
}

// duplicate reports an older Subnet that records the same VLAN, VNI or
// route target, which can only happen when status was restored or edited.
func (r *SubnetReconciler) duplicate(ctx context.Context, subnet *api.Subnet) (string, error) {
	list := &api.SubnetList{}
	if err := r.reader().List(ctx, list); err != nil {
		return "", err
	}
	for i := range list.Items {
		o := &list.Items[i]
		if o.UID == subnet.UID || !olderThan(o, subnet) {
			continue
		}
		if o.Status.VLANID == subnet.Status.VLANID || o.Status.VNI == subnet.Status.VNI || o.Status.RouteTarget == subnet.Status.RouteTarget {
			return fmt.Sprintf("VLAN %d, VNI %d or route target %s is also recorded by the older Subnet %s", subnet.Status.VLANID, subnet.Status.VNI, subnet.Status.RouteTarget, o.Name), nil
		}
	}
	return "", nil
}

// ---------------------------------------------------------------------------
// External

// ExternalReconciler compiles Externals.
type ExternalReconciler struct{ *IntentCompiler }

var externalProductKinds = []string{"L3Interface", "BGP", "BGPPeer"}

//nolint:gocyclo // Dependencies, duplicates and one product set.
func (r *ExternalReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	ext := &api.External{}
	if err := r.Get(ctx, req.NamespacedName, ext); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !ext.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}
	owner := intentOwner{kind: intentKindExternal, obj: ext}
	var problems []intentProblem
	var desired []intentProduct
	sw := ext.Spec.Switch
	vpc := &api.VPC{}
	keep := false
	err := r.Get(ctx, client.ObjectKey{Name: ext.Spec.VPC}, vpc)
	switch {
	case apierrors.IsNotFound(err):
		problems = append(problems, intentProblem{intentReasonDependencyMissing, fmt.Sprintf("VPC %s does not exist", ext.Spec.VPC)})
	case err != nil:
		return ctrl.Result{}, err
	case !vpc.DeletionTimestamp.IsZero():
		problems = append(problems, intentProblem{intentReasonDependencyMissing, fmt.Sprintf("VPC %s is being deleted", ext.Spec.VPC)})
	case vpc.Status.VRF == "":
		problems = append(problems, intentProblem{intentReasonPending, fmt.Sprintf("VPC %s has no VRF yet", ext.Spec.VPC)})
		keep = true
	default:
		switches, err := r.selectedSwitches(ctx, vpc)
		if err != nil {
			problems = append(problems, intentProblem{intentReasonDependencyMissing, fmt.Sprintf("VPC %s: %v", vpc.Name, err)})
			keep = true
			break
		}
		if !containsString(switches, sw) {
			problems = append(problems, intentProblem{intentReasonDependencyMissing, fmt.Sprintf("switch %s is not selected by VPC %s", sw, vpc.Name)})
			break
		}
		if dup, err := r.duplicate(ctx, ext); err != nil {
			return ctrl.Result{}, err
		} else if dup != "" {
			problems = append(problems, intentProblem{intentReasonConflict, dup})
			break
		}
		underlay, err := r.defaultBGP(ctx, sw)
		if err != nil {
			return ctrl.Result{}, err
		}
		if underlay == nil {
			problems = append(problems, intentProblem{intentReasonDependencyMissing, fmt.Sprintf("switch %s has no single managed default-VRF SwitchBGP to take the ASN and router ID from", sw)})
			keep = true
			break
		}
		prefixes, err := r.vpcPrefixes(ctx, vpc.Name)
		if err != nil {
			return ctrl.Result{}, err
		}
		if len(prefixes) > 256 {
			problems = append(problems, intentProblem{intentReasonNotRepresentable, fmt.Sprintf("VPC %s has %d Subnet prefixes; a SwitchBGP advertises at most 256", vpc.Name, len(prefixes))})
			keep = true
			break
		}
		local, err := netip.ParsePrefix(string(ext.Spec.Address))
		if err != nil {
			problems = append(problems, intentProblem{intentReasonInvalid, fmt.Sprintf("address %q is not an interface address", ext.Spec.Address)})
			keep = true
			break
		}
		family := "ipv4Unicast"
		if local.Addr().Is6() {
			family = "ipv6Unicast"
		}
		vrf := api.NetworkVRFName(vpc.Status.VRF)
		name := intentObjectName("external", ext.Name)
		l3 := r.newProduct(owner, "L3Interface", sw, name)
		l3.object.(*api.SwitchL3Interface).Spec = api.SwitchL3InterfaceSpec{
			NetworkResourceSpec: manageOn(sw), Name: ext.Spec.InterfaceName, VRF: vrf, Addresses: []api.NetworkInterfaceAddress{ext.Spec.Address},
		}
		bgp := r.newProduct(owner, "BGP", sw, name)
		bgp.object.(*api.SwitchBGP).Spec = api.SwitchBGPSpec{
			NetworkResourceSpec: manageOn(sw), Mode: "Unified", VRF: vrf, LocalASN: underlay.Spec.LocalASN, RouterID: underlay.Spec.RouterID, Prefixes: prefixes,
		}
		imports := sortedStrings(ext.Spec.ImportPrefixes)
		peer := r.newProduct(owner, "BGPPeer", sw, name)
		peer.object.(*api.SwitchBGPPeer).Spec = api.SwitchBGPPeerSpec{
			NetworkResourceSpec: manageOn(sw), VRF: vrf, Address: ext.Spec.Peer.Address, RemoteASN: ext.Spec.Peer.ASN,
			LocalAddress: api.NetworkIP(local.Addr().String()), AddressFamilies: []string{family}, AdminState: api.AdminStateUp,
			MaxPrefixes: 1000, ImportPrefixes: imports,
		}
		desired = append(desired, l3, bgp, peer)
	}
	var results []writeResult
	var switches []string
	if keep {
		results, err = r.currentProducts(ctx, owner, externalProductKinds)
		if err != nil {
			return ctrl.Result{}, err
		}
		switches = ext.Status.Switches
	} else {
		var writeProblems []intentProblem
		results, writeProblems, err = r.writeProducts(ctx, owner, externalProductKinds, desired)
		if err != nil {
			return ctrl.Result{}, err
		}
		problems = append(problems, writeProblems...)
		if len(desired) > 0 {
			switches = []string{sw}
		}
	}
	status := intentStatus(ext.Status, ext.Generation, switches, problems, results)
	if !equality.Semantic.DeepEqual(&status, &ext.Status) {
		ext.Status = status
		if err := r.Status().Update(ctx, ext); err != nil {
			return ctrl.Result{}, fmt.Errorf("update External status: %w", err)
		}
	}
	return retryAfter(problems), nil
}

func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// duplicate reports an older External on the same switch for the same VPC
// (one BGP instance per VRF) or the same interface.
func (r *ExternalReconciler) duplicate(ctx context.Context, ext *api.External) (string, error) {
	list := &api.ExternalList{}
	if err := r.reader().List(ctx, list); err != nil {
		return "", err
	}
	for i := range list.Items {
		o := &list.Items[i]
		if o.UID == ext.UID || o.Spec.Switch != ext.Spec.Switch || !o.DeletionTimestamp.IsZero() || !olderThan(o, ext) {
			continue
		}
		if o.Spec.VPC == ext.Spec.VPC {
			return fmt.Sprintf("the older External %s already connects VPC %s on switch %s", o.Name, ext.Spec.VPC, ext.Spec.Switch), nil
		}
		if o.Spec.InterfaceName == ext.Spec.InterfaceName {
			return fmt.Sprintf("the older External %s already uses %s on switch %s", o.Name, ext.Spec.InterfaceName, ext.Spec.Switch), nil
		}
	}
	return "", nil
}

// defaultBGP returns the switch's single managed default-VRF SwitchBGP that
// the intent layer did not create.
func (r *ExternalReconciler) defaultBGP(ctx context.Context, sw string) (*api.SwitchBGP, error) {
	list := &api.SwitchBGPList{}
	if err := r.List(ctx, list); err != nil {
		return nil, err
	}
	var found *api.SwitchBGP
	for i := range list.Items {
		b := &list.Items[i]
		if b.Spec.SwitchRef.Name != sw || (b.Spec.VRF != "" && b.Spec.VRF != "default") || b.Spec.ManagementPolicy != api.NetworkManagementPolicyManage || !b.DeletionTimestamp.IsZero() {
			continue
		}
		if kind, _ := intentControllerOf(b); kind != "" {
			continue
		}
		if found != nil {
			return nil, nil
		}
		found = b
	}
	return found, nil
}

// vpcPrefixes returns the canonical prefixes of the VPC's Subnets.
func (r *ExternalReconciler) vpcPrefixes(ctx context.Context, vpc string) ([]api.NetworkPrefix, error) {
	list := &api.SubnetList{}
	if err := r.List(ctx, list); err != nil {
		return nil, err
	}
	seen := map[api.NetworkPrefix]bool{}
	var out []api.NetworkPrefix
	for i := range list.Items {
		s := &list.Items[i]
		if s.Spec.VPC != vpc || !s.DeletionTimestamp.IsZero() || seen[s.Spec.Prefix] {
			continue
		}
		seen[s.Spec.Prefix] = true
		out = append(out, s.Spec.Prefix)
	}
	return sortedStrings(out), nil
}

// ---------------------------------------------------------------------------
// VPCPeering

// VPCPeeringReconciler validates VPCPeerings. Route leaking between VRFs is
// not in SwitchConfig schema version 1, so it produces nothing.
type VPCPeeringReconciler struct{ *IntentCompiler }

func (r *VPCPeeringReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	peering := &api.VPCPeering{}
	if err := r.Get(ctx, req.NamespacedName, peering); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !peering.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}
	var problems []intentProblem
	for _, name := range peering.Spec.VPCs {
		vpc := &api.VPC{}
		if err := r.Get(ctx, client.ObjectKey{Name: name}, vpc); err != nil {
			if !apierrors.IsNotFound(err) {
				return ctrl.Result{}, err
			}
			problems = append(problems, intentProblem{intentReasonDependencyMissing, fmt.Sprintf("VPC %s does not exist", name)})
		}
	}
	problems = append(problems, intentProblem{intentReasonNotRepresentable,
		"route leaking between the VRFs of two VPCs (a static route with a next-hop VRF, or BGP VRF route import) is not in SwitchConfig schema version 1; no device objects are produced"})
	status := intentStatus(peering.Status, peering.Generation, nil, problems, nil)
	if !equality.Semantic.DeepEqual(&status, &peering.Status) {
		peering.Status = status
		if err := r.Status().Update(ctx, peering); err != nil {
			return ctrl.Result{}, fmt.Errorf("update VPCPeering status: %w", err)
		}
	}
	return ctrl.Result{}, nil
}

// ---------------------------------------------------------------------------
// Setup

// SetupWithManager registers the VPC, Subnet, External and VPCPeering
// controllers. Each runs one worker, so allocations of one kind are
// serialized; allocation reads go to the API server, not the cache.
func (c *IntentCompiler) SetupWithManager(mgr ctrl.Manager) error {
	if err := c.Validate(); err != nil {
		return err
	}
	if c.APIReader == nil {
		c.APIReader = mgr.GetAPIReader()
	}
	all := func(list client.ObjectList) handler.EventHandler {
		return handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, _ client.Object) []reconcile.Request {
			if err := c.List(ctx, list); err != nil {
				return nil
			}
			var reqs []reconcile.Request
			_ = meta.EachListItem(list, func(item runtime.Object) error {
				reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKey{Name: item.(client.Object).GetName()}})
				return nil
			})
			return reqs
		})
	}
	byVPC := func(list client.ObjectList, vpcOf func(runtime.Object) string) handler.EventHandler {
		return handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []reconcile.Request {
			name := obj.GetName()
			if s, ok := obj.(*api.Subnet); ok {
				name = s.Spec.VPC
			}
			if err := c.List(ctx, list); err != nil {
				return nil
			}
			var reqs []reconcile.Request
			_ = meta.EachListItem(list, func(item runtime.Object) error {
				if vpcOf(item) == name {
					reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKey{Name: item.(client.Object).GetName()}})
				}
				return nil
			})
			return reqs
		})
	}
	switchMembership := builder.WithPredicates(predicate.Or(predicate.LabelChangedPredicate{}, predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			return !e.ObjectOld.GetDeletionTimestamp().Equal(e.ObjectNew.GetDeletionTimestamp())
		},
	}))
	one := crcontroller.Options{MaxConcurrentReconciles: 1}
	if err := ctrl.NewControllerManagedBy(mgr).Named("intent-vpc").WithOptions(one).
		For(&api.VPC{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Owns(&api.SwitchVRF{}).
		Watches(&api.Switch{}, all(&api.VPCList{}), switchMembership).
		Complete(&VPCReconciler{c}); err != nil {
		return err
	}
	subnetOfVPC := func(o runtime.Object) string { return o.(*api.Subnet).Spec.VPC }
	if err := ctrl.NewControllerManagedBy(mgr).Named("intent-subnet").WithOptions(one).
		For(&api.Subnet{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Owns(&api.SwitchVLAN{}).Owns(&api.SwitchVLANVNI{}).Owns(&api.SwitchL3Interface{}).
		Watches(&api.VPC{}, byVPC(&api.SubnetList{}, subnetOfVPC)).
		Watches(&api.Switch{}, all(&api.SubnetList{}), switchMembership).
		Watches(&api.SwitchVXLANTunnel{}, all(&api.SubnetList{}), builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Complete(&SubnetReconciler{c}); err != nil {
		return err
	}
	externalOfVPC := func(o runtime.Object) string { return o.(*api.External).Spec.VPC }
	if err := ctrl.NewControllerManagedBy(mgr).Named("intent-external").WithOptions(one).
		For(&api.External{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Owns(&api.SwitchL3Interface{}).Owns(&api.SwitchBGP{}).Owns(&api.SwitchBGPPeer{}).
		Watches(&api.VPC{}, byVPC(&api.ExternalList{}, externalOfVPC)).
		Watches(&api.Subnet{}, byVPC(&api.ExternalList{}, externalOfVPC), builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&api.Switch{}, all(&api.ExternalList{}), switchMembership).
		Watches(&api.SwitchBGP{}, all(&api.ExternalList{}), builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Complete(&ExternalReconciler{c}); err != nil {
		return err
	}
	return ctrl.NewControllerManagedBy(mgr).Named("intent-vpcpeering").WithOptions(one).
		For(&api.VPCPeering{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&api.VPC{}, all(&api.VPCPeeringList{})).
		Complete(&VPCPeeringReconciler{c})
}
