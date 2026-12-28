// SPDX-License-Identifier: Apache-2.0

package kubectlsonic

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet"
)

// recreateMargin is how long after the enrollment the SwitchConfig must have
// been created. The two times come from different clocks: the enrollment
// server's and kube-apiserver's.
const recreateMargin = time.Minute

// notReinstalled lists why the cluster does not show that the switch was
// reinstalled for its current provisioning generation and that its network
// journal holds no record of push delivery. It is empty when it does.
func notReinstalled(sw *api.Switch, sc *api.SwitchConfig) []string {
	var out []string
	miss := func(format string, a ...any) { out = append(out, fmt.Sprintf(format, a...)) }
	if !sw.DeletionTimestamp.IsZero() {
		miss("the Switch is being deleted")
	}
	if !sw.UsesSwitchlet() {
		miss("the Switch is still set to push delivery, which was removed: reinstall the switch and set spec.configDelivery Switchlet")
	}
	gen, st := sw.Spec.ProvisioningGeneration, &sw.Status
	switch {
	case gen <= 0:
		miss("spec.provisioningGeneration of the Switch is not set")
	case st.EnrolledProvisioningGeneration != gen:
		miss("the switch enrolled for provisioning generation %d, not for the current one, %d", st.EnrolledProvisioningGeneration, gen)
	case st.PendingEnrollmentGrant != nil:
		miss("the enrollment for provisioning generation %d is not finished: its certificate is not issued yet", gen)
	}
	var redeemed *metav1.Time
	if e := st.Enrollment; e != nil && e.ProvisioningGeneration == gen {
		redeemed = e.RedeemedAt
	}
	if redeemed == nil {
		miss("the Switch does not record when the switch enrolled (status.enrollment.redeemedAt) for provisioning generation %d", gen)
	}
	if !meta.IsStatusConditionTrue(st.Conditions, api.SwitchConditionSwitchletConnected) {
		miss("the switchlet is not connected (condition SwitchletConnected)")
	}
	if sc == nil {
		miss("there is no SwitchConfig")
		return out
	}
	if !metav1.IsControlledBy(sc, sw) {
		miss("the SwitchConfig belongs to another Switch object")
	}
	if redeemed != nil && !sc.CreationTimestamp.After(redeemed.Add(recreateMargin)) {
		// The switchlet looks for push records only before it applies a
		// SwitchConfig object whose generation the switch does not know yet.
		miss("the SwitchConfig (created %s) is not from after the enrollment (%s): delete it once with kubectl delete switchconfig -n %s %s, at least a minute after the enrollment; the manager creates it again, and the switchlet then checks its network journal",
			sc.CreationTimestamp.UTC().Format(time.RFC3339), redeemed.UTC().Format(time.RFC3339), sc.Namespace, sc.Name)
	}
	if sc.Status.OwnershipAcceptedGeneration != 0 {
		miss("push delivery wrote the status of the SwitchConfig")
	}
	configured := meta.FindStatusCondition(sc.Status.Conditions, api.SwitchConfigConditionConfigured)
	switch {
	case sc.Status.Driver == nil || sc.Status.Driver.Name == "" || configured == nil:
		miss("the switchlet has not reported on the SwitchConfig yet")
	case configured.Status != metav1.ConditionTrue || configured.ObservedGeneration != sc.Generation || sc.Status.AppliedGeneration != sc.Generation:
		miss("the switchlet has not applied generation %d of the SwitchConfig: Configured is %s for generation %d (%s): %s",
			sc.Generation, configured.Status, configured.ObservedGeneration, configured.Reason, configured.Message)
	}
	return out
}

// uncheckedJournal is the journal the finalizers of d stand for, when the
// switchlet does not check it, or "".
func uncheckedJournal(d *deviceObject) string {
	switch {
	case slices.Contains(d.pushFinalizers(), vlanAuthorityFinalizer):
		return "/host/sonic-operator-vlan-journal must hold no vlan-*.json"
	case !switchlet.SupportedKind(d.networkKind()):
		return fmt.Sprintf("/host/sonic-operator-network-journal/network.json must hold no record of kind %s", d.networkKind())
	}
	return ""
}

// ReleaseFinalizers removes the finalizers of push delivery from the objects
// of a switch that was reinstalled for its switchlet. It changes nothing
// unless notReinstalled finds nothing, nor without yes, nor when an object
// depends on a journal the switchlet does not check, without journalsChecked.
func ReleaseFinalizers(ctx context.Context, c client.Client, namespace, name string, journalsChecked, yes bool, out io.Writer) error {
	// The objects are read before the proof, and changed only at the version
	// read here: the proof is never older than what it is applied to.
	objs, err := deviceObjects(ctx, c, name)
	if err != nil {
		return err
	}
	sw, sc, err := switchAndConfig(ctx, c, namespace, name)
	if err != nil {
		return err
	}
	var held []*deviceObject
	var journals []string
	for _, d := range objs {
		if len(d.pushFinalizers()) == 0 {
			continue
		}
		if recorded, err := d.recordedSwitch(); err != nil {
			return err
		} else if d.switchName != name || (recorded != "" && recorded != name) {
			return fmt.Errorf("%s is for switch %s, but push delivery recorded a request to switch %s on it; nothing was changed", d, d.switchName, recorded)
		}
		held = append(held, d)
		if j := uncheckedJournal(d); j != "" && !slices.Contains(journals, j) {
			journals = append(journals, j)
		}
	}
	if len(held) == 0 {
		_, _ = fmt.Fprintf(out, "No object of %s carries a finalizer of push delivery\n", EscapeLine(name))
		return nil
	}
	if missing := notReinstalled(sw, sc); len(missing) > 0 {
		return fmt.Errorf("it is not proven that %s was reinstalled and holds no state of push delivery; nothing was changed: %s", name, strings.Join(missing, "; "))
	}
	for _, d := range held {
		note := ""
		if !d.GetDeletionTimestamp().IsZero() {
			note = " (being deleted: without another finalizer it is gone)"
		}
		_, _ = fmt.Fprintf(out, "%s: remove %s%s\n", EscapeLine(d.String()), strings.Join(d.pushFinalizers(), ", "), note)
	}
	if len(journals) > 0 && !journalsChecked {
		return fmt.Errorf("the switchlet does not check every journal these finalizers stand for; nothing was changed. Look on the switch, and repeat with --journals-checked if it is so: %s", strings.Join(journals, "; "))
	}
	if !yes {
		return errors.New("nothing was changed; if SONiC was installed again through ONIE, which the cluster cannot show, repeat with --yes to remove these finalizers")
	}
	for i, d := range held {
		if err := releaseObject(ctx, c, d); err != nil {
			return fmt.Errorf("%s: %w; %d of %d objects were changed, run the command again for the rest", d, err, i, len(held))
		}
	}
	_, _ = fmt.Fprintf(out, "Removed the finalizers of %d objects\n", len(held))
	for _, d := range held {
		if v, ok := d.Object.(*api.SwitchVLAN); ok && v.DeletionTimestamp.IsZero() {
			_, _ = fmt.Fprintf(out, "%s stays out of the SwitchConfig: delete it and create an Owned SwitchVLAN for VLAN %d\n", EscapeLine(d.String()), v.Spec.VLANID)
		}
	}
	return nil
}

func releaseObject(ctx context.Context, c client.Client, d *deviceObject) error {
	before, ok := d.DeepCopyObject().(client.Object)
	if !ok {
		return errors.New("not an object")
	}
	d.SetFinalizers(slices.DeleteFunc(slices.Clone(d.GetFinalizers()), func(f string) bool {
		return f == networkRecoveryFinalizer || f == vlanAuthorityFinalizer
	}))
	annotations := d.GetAnnotations()
	delete(annotations, networkRequestAnnotation)
	d.SetAnnotations(annotations)
	return client.IgnoreNotFound(c.Patch(ctx, d.Object, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})))
}
