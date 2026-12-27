// SPDX-License-Identifier: Apache-2.0

package kubectlsonic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"sort"
	"strings"

	"github.com/spf13/cobra"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet"
)

// The finalizers and annotation of the manager's push delivery (see
// internal/controller, which this plugin does not import).
const (
	networkRecoveryFinalizer = "sonic.k8c.io/network-recovery"
	networkRequestAnnotation = "sonic.k8c.io/network-request"
	vlanAuthorityFinalizer   = "sonic.k8c.io/vlan-authority"
	vlanAuthorityTarget      = "sonic.k8c.io/vlan-authority-target"
)

// compiledCondition is the condition the SwitchConfig compiler sets on a
// Switch and on each of its device objects.
const compiledCondition = "Compiled"

// ErrNotReady is returned by reprovision check when the switch must not be
// reinstalled for switchlet delivery yet.
var ErrNotReady = errors.New("the switch is not ready to move to the switchlet")

func reprovisionCommand(o *Options) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "reprovision",
		Short: "Help to move a push-managed switch to the switchlet by reinstalling it",
	}
	cmd.AddCommand(reprovisionCheckCommand(o), reprovisionFinalizersCommand(o))
	// NewCommand escapes the errors of its direct children only.
	for _, c := range cmd.Commands() {
		run := c.RunE
		c.RunE = func(cmd *cobra.Command, args []string) error { return escapeError(run(cmd, args)) }
	}
	return cmd
}

func reprovisionCheckCommand(o *Options) *cobra.Command {
	return &cobra.Command{
		Use:   "check SWITCH",
		Short: "List what the switchlet cannot take, before the switch is reinstalled",
		Long: `List what has to change before a push-managed switch is reinstalled for
delivery by its switchlet. The SwitchConfig is checked with the switchlet's own
translation, so the plugin must be of the same version as the switchlet that
will be installed. The command only reads the cluster; it does not see the
switch, nor whether the values in the switch's Secret are valid.

A blocker must be solved first, and the command then exits with 2. A warning
needs attention, but does not stop the move.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := o.client()
			if err != nil {
				return err
			}
			return CheckReprovision(cmd.Context(), c, o.Namespace, args[0], o.out())
		},
	}
}

func reprovisionFinalizersCommand(o *Options) *cobra.Command {
	var yes, journals bool
	cmd := &cobra.Command{
		Use:   "finalizers SWITCH --yes",
		Short: "Remove the finalizers push delivery left on the objects of a reinstalled switch",
		Long: `Remove the finalizers sonic.k8c.io/network-recovery and
sonic.k8c.io/vlan-authority, and the recorded request of the first
(annotation sonic.k8c.io/network-request), from the objects of a switch that
was reinstalled and is now delivered by its switchlet. They stand for journals
of push delivery on the switch, which the reinstall cleared. No other
finalizer is touched.

The command changes nothing unless the cluster shows that the switch enrolled
for its current spec.provisioningGeneration, and that its switchlet applied a
SwitchConfig created after that. The switchlet refuses such a SwitchConfig on a
switch whose network journal still holds push records (PushDeliveryState).
Delete the SwitchConfig once after the enrollment; the manager creates it again.

The cluster cannot show the reinstall itself, only that the switch enrolled
again and that the network journal its switchlet uses holds no push records:
--yes also confirms that SONiC was installed again through ONIE.

The switchlet does not look at every journal. For objects that depend on
another one, the command names what to look at on the switch, and needs
--journals-checked.

Without --yes the command prints what it would change.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := o.client()
			if err != nil {
				return err
			}
			return ReleaseFinalizers(cmd.Context(), c, o.Namespace, args[0], journals, yes, o.out())
		},
	}
	cmd.Flags().BoolVar(&yes, "yes", false, "Confirm the change, and that SONiC was installed again through ONIE")
	cmd.Flags().BoolVar(&journals, "journals-checked", false, "Confirm that you looked on the switch and that the journals the command names hold no record of push delivery")
	return cmd
}

// deviceObject is an object of the API that configures one switch.
type deviceObject struct {
	client.Object
	kind       string
	switchName string
	policy     string
	conditions []metav1.Condition
}

func (d *deviceObject) String() string { return d.kind + " " + d.GetName() }

// networkKind is the name of the object's kind in the switch's network
// journal and in the switchlet.
func (d *deviceObject) networkKind() string {
	if d.kind == "SwitchInterface" {
		return "Port"
	}
	return strings.TrimPrefix(d.kind, "Switch")
}

// recordedSwitch is the switch of the request push delivery recorded on the
// object, or "" without one.
func (d *deviceObject) recordedSwitch() (string, error) {
	raw := d.GetAnnotations()[networkRequestAnnotation]
	if raw == "" {
		return "", nil
	}
	var r struct {
		SwitchRef struct {
			Name string `json:"name"`
		} `json:"switchRef"`
	}
	if err := json.Unmarshal([]byte(raw), &r); err != nil || r.SwitchRef.Name == "" {
		return "", fmt.Errorf("%s: the annotation %s names no switch", d, networkRequestAnnotation)
	}
	return r.SwitchRef.Name, nil
}

// pushFinalizers are the finalizers of push delivery the object carries.
func (d *deviceObject) pushFinalizers() []string {
	var out []string
	for _, f := range d.GetFinalizers() {
		if f == networkRecoveryFinalizer || f == vlanAuthorityFinalizer {
			out = append(out, f)
		}
	}
	return out
}

// deviceKinds are the kinds of the API whose spec has a switchRef, found by
// their Go types so that a new kind is not forgotten here.
func deviceKinds(scheme *runtime.Scheme) []string {
	var kinds []string
	for kind, t := range scheme.KnownTypes(api.GroupVersion) {
		spec, ok := t.FieldByName("Spec")
		if !ok || spec.Type.Kind() != reflect.Struct || !scheme.Recognizes(api.GroupVersion.WithKind(kind+"List")) {
			continue
		}
		if _, ok := spec.Type.FieldByName("SwitchRef"); ok {
			kinds = append(kinds, kind)
		}
	}
	sort.Strings(kinds)
	return kinds
}

// deviceObjects lists every object that configures the switch, or for which
// push delivery recorded a request to it.
func deviceObjects(ctx context.Context, c client.Client, name string) ([]*deviceObject, error) {
	var out []*deviceObject
	for _, kind := range deviceKinds(c.Scheme()) {
		obj, err := c.Scheme().New(api.GroupVersion.WithKind(kind + "List"))
		if err != nil {
			return nil, err
		}
		list, ok := obj.(client.ObjectList)
		if !ok {
			return nil, fmt.Errorf("%sList is not a list", kind)
		}
		if err := c.List(ctx, list); err != nil {
			if meta.IsNoMatchError(err) {
				continue // The CRD is not installed: there are no objects.
			}
			return nil, fmt.Errorf("listing %s objects: %w", kind, err)
		}
		items, err := meta.ExtractList(list)
		if err != nil {
			return nil, err
		}
		for _, item := range items {
			d, err := newDeviceObject(kind, item)
			if err != nil {
				return nil, err
			}
			recorded, err := d.recordedSwitch()
			if err != nil && d.switchName == name {
				return nil, err
			}
			if d.switchName == name || recorded == name {
				out = append(out, d)
			}
		}
	}
	return out, nil
}

func newDeviceObject(kind string, item runtime.Object) (*deviceObject, error) {
	o, ok := item.(client.Object)
	if !ok {
		return nil, fmt.Errorf("%s is not an object", kind)
	}
	d := &deviceObject{Object: o, kind: kind}
	v := reflect.ValueOf(item).Elem()
	if ref := reflect.Indirect(v.FieldByName("Spec").FieldByName("SwitchRef")); ref.IsValid() {
		d.switchName = ref.FieldByName("Name").String()
	}
	if p := v.FieldByName("Spec").FieldByName("ManagementPolicy"); p.IsValid() {
		d.policy = p.String()
	}
	if st := v.FieldByName("Status"); st.IsValid() {
		if f := st.FieldByName("Conditions"); f.IsValid() {
			d.conditions, _ = f.Interface().([]metav1.Condition)
		}
	}
	return d, nil
}

// switchAndConfig reads the Switch and its SwitchConfig, which is nil when
// there is none.
func switchAndConfig(ctx context.Context, c client.Client, namespace, name string) (*api.Switch, *api.SwitchConfig, error) {
	sw := &api.Switch{}
	if err := c.Get(ctx, client.ObjectKey{Name: name}, sw); err != nil {
		return nil, nil, err
	}
	sc := &api.SwitchConfig{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, sc); err != nil {
		if apierrors.IsNotFound(err) {
			return sw, nil, nil
		}
		return nil, nil, err
	}
	return sw, sc, nil
}

type findings struct{ blockers, warnings []string }

func (f *findings) block(format string, a ...any) {
	f.blockers = append(f.blockers, fmt.Sprintf(format, a...))
}
func (f *findings) warn(format string, a ...any) {
	f.warnings = append(f.warnings, fmt.Sprintf(format, a...))
}

// CheckReprovision prints what stands against moving the switch to the
// switchlet by a reinstall. It returns ErrNotReady when there are blockers.
func CheckReprovision(ctx context.Context, c client.Client, namespace, name string, out io.Writer) error {
	sw, sc, err := switchAndConfig(ctx, c, namespace, name)
	if err != nil {
		return err
	}
	objs, err := deviceObjects(ctx, c, name)
	if err != nil {
		return err
	}
	f := &findings{}
	checkSwitch(f, sw)
	checkConfig(f, sw, sc)
	checkObjects(f, sw, objs)
	f.warn("the reinstall erases everything on the switch that is not in the cluster, such as configuration made by hand: keep a copy of /etc/sonic/config_db.json and compare it with the SwitchConfig")

	section := func(title string, lines []string) {
		_, _ = fmt.Fprintf(out, "%s: %d\n", title, len(lines))
		for _, l := range lines {
			_, _ = fmt.Fprintf(out, "  - %s\n", EscapeLine(l))
		}
	}
	section("Blockers", f.blockers)
	section("Warnings", f.warnings)
	if n := len(f.blockers); n > 0 {
		return fmt.Errorf("%w: %d blockers", ErrNotReady, n)
	}
	_, _ = fmt.Fprintf(out, "%s has no known blocker\n", EscapeLine(name))
	return nil
}

func checkSwitch(f *findings, sw *api.Switch) {
	if !sw.DeletionTimestamp.IsZero() {
		f.block("the Switch is being deleted")
	}
	if sw.Spec.SerialNumber == "" {
		f.block("spec.serialNumber of the Switch is empty: the enrollment is bound to it")
	}
	if sw.Spec.MacAddress == "" {
		f.block("spec.macAddress of the Switch is empty: the enrollment is bound to it")
	}
	if sw.Spec.ZTP == nil || sw.Spec.ZTP.SourceAddress == "" {
		f.warn("spec.ztp.sourceAddress of the Switch is not set: the provisioning server must know the switch by another address it already has")
	}
	if sw.Spec.NextBootMode == api.NextBootModeInstallOS {
		f.warn("spec.nextBootMode of the Switch is InstallOS: every later reboot of the switch installs SONiC again, and it then cannot enroll without a new provisioning window. Set it to None")
	}
	for _, ct := range sw.Spec.Containers {
		f.warn("ZTP starts the container %s of spec.containers on the reinstalled switch: remove it if it runs the push agent, or an agent with --switchlet while ZTP is to install the switchlet", ct.Name)
	}
	if sw.Spec.Paused {
		f.warn("the Switch is paused (spec.paused): resume it before the reinstall, or its SwitchConfig is not updated")
	}
}

func checkConfig(f *findings, sw *api.Switch, sc *api.SwitchConfig) {
	if sc == nil {
		f.block("there is no SwitchConfig: run the manager with --enable-switchconfig-compiler and check again")
		return
	}
	if cond := meta.FindStatusCondition(sw.Status.Conditions, compiledCondition); cond != nil && cond.Status == metav1.ConditionFalse {
		f.block("the SwitchConfig is not up to date with the objects: Compiled is False (%s): %s", cond.Reason, cond.Message)
	}
	if err := switchlet.CheckSwitchConfig(sc); err != nil {
		var unsupported *switchlet.UnsupportedError
		if errors.As(err, &unsupported) {
			for _, p := range unsupported.Parts {
				f.block("SwitchConfig: the switchlet does not apply %s", p)
			}
			f.warn("the rest of the SwitchConfig is checked once the switchlet applies all of its parts: run the check again then")
		} else {
			f.block("SwitchConfig: the switchlet refuses it: %v", err)
		}
	}
	const upWarning = "%s is Up: a reinstalled switch refuses a peer that is created as Up, and rolls the whole generation back. Set it to Down before the reinstall, and to Up once the generation with it Down is applied"
	for _, p := range sc.Spec.BGPPeers {
		if p.AdminState == api.AdminStateUp {
			vrf := string(p.VRF)
			if vrf == "" {
				vrf = "default"
			}
			f.warn(upWarning, "BGP peer "+string(p.Address)+" (VRF "+vrf+")")
		}
	}
	for _, p := range sc.Spec.EVPNPeers {
		if p.AdminState == api.AdminStateUp {
			f.warn(upWarning, "EVPN peer "+string(p.Address))
		}
	}
	unifiedBase := sw.Spec.BaseConfiguration != nil && sw.Spec.BaseConfiguration.FRRMode == api.FRRModeUnified
	if len(sc.Spec.BGP) > 0 && !unifiedBase {
		f.warn("the switch runs BGP, but spec.baseConfiguration.frrMode of the Switch is not Unified: unless the new image starts in unified mode, the switchlet refuses the SwitchConfig (RoutingModeMismatch)")
	}
}

func checkObjects(f *findings, sw *api.Switch, objs []*deviceObject) {
	finalized, observed := 0, 0
	for _, d := range objs {
		if len(d.pushFinalizers()) > 0 {
			finalized++
		}
		reported := false
		block := func(format string, a ...any) { f.block(format, a...); reported = true }
		switch o := d.Object.(type) {
		case *api.SwitchVLAN:
			switch {
			case authoritativeVLAN(o):
				block("%s (VLAN %d) is Authoritative, which needs push delivery. While the switch is still delivered by push, set deletionPolicy Orphan, delete it, and create an Owned SwitchVLAN once it is gone", d, o.Spec.VLANID)
			}
		case *api.SwitchMLAG:
			if d.policy != string(api.NetworkManagementPolicyObserve) {
				f.warn("%s: the MLAG of the pair with %s is down from the reinstall of the first switch until both switches run their switchlets and are released. Hosts and switches attached through the pair then have no redundancy", d, o.Spec.PeerSwitchRef.Name)
			}
		case *api.SwitchPortBreakout:
			reported = checkBreakout(f, sw, d, o)
		case *api.SwitchFRRMigration:
			block("%s: the switchlet does not run FRR migrations. Delete it while the switch is still delivered by push, and set spec.baseConfiguration.frrMode of the Switch instead", d)
		default:
			if d.policy != string(api.NetworkManagementPolicyObserve) && !switchlet.SupportedKind(d.networkKind()) {
				block("%s: the switchlet does not apply this kind", d)
			}
		}
		if d.policy == string(api.NetworkManagementPolicyObserve) {
			observed++
		}
		if !d.GetDeletionTimestamp().IsZero() {
			block("%s is being deleted: wait until it is gone while the switch is still delivered by push", d)
		}
		if cond := meta.FindStatusCondition(d.conditions, compiledCondition); !reported && cond != nil && cond.Status == metav1.ConditionFalse {
			f.block("%s is not in the SwitchConfig (%s): %s", d, cond.Reason, cond.Message)
		}
	}
	if observed > 0 {
		f.warn("%d objects are only observed (managementPolicy Observe): the switchlet does not write them, and the reinstall erases what they describe", observed)
	}
	if finalized > 0 {
		f.warn("%d objects carry a finalizer of push delivery. After the reinstall, remove them with: kubectl sonic reprovision finalizers %s", finalized, sw.Name)
	}
}

// checkBreakout compares a SwitchPortBreakout with the breakouts the
// reinstalled switch gets at first boot. It reports whether it is a blocker:
// the compiler puts a managed one into the SwitchConfig, which the switchlet
// then refuses.
func checkBreakout(f *findings, sw *api.Switch, d *deviceObject, b *api.SwitchPortBreakout) bool {
	const field = "spec.baseConfiguration.breakouts of the Switch"
	base := ""
	if sw.Spec.BaseConfiguration != nil {
		for _, e := range sw.Spec.BaseConfiguration.Breakouts {
			if e.Port == b.Spec.Port {
				base = e.Mode
			}
		}
	}
	if d.policy == string(api.NetworkManagementPolicyObserve) {
		mode := b.Status.Mode
		if mode == "" {
			mode = b.Spec.Mode
		}
		switch base {
		case mode:
		case "":
			f.warn("%s observes %s in mode %s, but %s does not list the port: the reinstalled switch has the default ports of its platform there. Add {port: %s, mode: %s} if that is not the same", d, b.Spec.Port, mode, field, b.Spec.Port, mode)
		default:
			f.warn("%s observes %s in mode %s, but %s sets %s: the reinstalled switch gets other ports", d, b.Spec.Port, mode, field, base)
		}
		return false
	}
	switch base {
	case b.Spec.Mode:
		f.block("%s: the switchlet does not change port breakouts, and %s sets %s to %s already. Delete the object; the ports stay as they are until the reinstall", d, field, b.Spec.Port, base)
	case "":
		f.block("%s: the switchlet does not change port breakouts. Add {port: %s, mode: %s} to %s, which breaks out the port at first boot, and then delete the object", d, b.Spec.Port, b.Spec.Mode, field)
	default:
		f.block("%s sets %s to mode %s, but %s sets it to %s: the reinstalled switch would get other ports. Correct the one that is wrong, and then delete the object", d, b.Spec.Port, b.Spec.Mode, field, base)
	}
	if b.Status.Mode != "" && b.Status.Mode != b.Spec.Mode {
		f.warn("%s: %s is in mode %s on the switch, not in mode %s", d, b.Spec.Port, b.Status.Mode, b.Spec.Mode)
	}
	return true
}

// authoritativeVLAN reports whether push delivery still holds, or is to
// take, authority over the VLAN; the compiler leaves such a VLAN out.
func authoritativeVLAN(v *api.SwitchVLAN) bool {
	return v.Spec.ReconcilePolicy == api.VLANReconcilePolicyAuthoritative || slices.Contains(v.Finalizers, vlanAuthorityFinalizer) ||
		v.Status.OwnerID != "" || v.Annotations[vlanAuthorityTarget] != ""
}
