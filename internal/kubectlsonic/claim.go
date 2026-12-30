// SPDX-License-Identifier: Apache-2.0

package kubectlsonic

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/switchcommand"
)

func claimCommand(o *Options) *cobra.Command {
	f := &runFlags{}
	var yes bool
	cmd := &cobra.Command{
		Use:   "claim SWITCH VLAN... --yes",
		Short: "Take full ownership of adopted VLANs and their members, so that Kubernetes can remove them",
		Long: `Take full ownership of VLANs that were on the switch before the operator
managed them, and of all their current members. VLAN is a VLAN ID; each needs a
SwitchVLAN with managementPolicy Manage. All of them are claimed, or none.

The configuration is not changed: the switch only records the VLAN and its
members as the operator's. From then on the SwitchVLAN's reconcilePolicy Owned
and deletionPolicy Delete apply to them as if the operator had added them.

The claim names the SwitchVLAN and its members. The switch refuses it unless its
applied configuration and its CONFIG_DB have exactly these, so a member that
someone added by hand never becomes the operator's. It also refuses it while a
SwitchConfig transaction is in flight. A claim can be repeated.

Without --yes, it prints what would be claimed and issues nothing. With --yes,
it reads the SwitchVLANs again and prints what it claims: a change since an
earlier call without --yes is included, not refused.`,
		Args: cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := o.client()
			if err != nil {
				return err
			}
			vlans, summary, err := vlansToClaim(cmd.Context(), c, o.Namespace, args[0], args[1:])
			if err != nil {
				return err
			}
			req, err := f.request(o, api.SwitchCommandClaimVLANs)
			if err != nil {
				return err
			}
			req.VLANs = vlans
			if _, err := switchcommand.Validate(&req); err != nil {
				return err
			}
			_, _ = fmt.Fprint(o.out(), summary)
			if !yes {
				return errors.New("nothing was claimed. The operator may remove claimed members and VLANs later, also those it did not add; repeat with --yes")
			}
			st, err := o.execute(cmd.Context(), args[0], req, f)
			if err != nil || st == nil {
				return err
			}
			return o.printResult(args[0], st)
		},
	}
	f.add(cmd, false)
	cmd.Flags().BoolVar(&yes, "yes", false, "Confirm the claim")
	return cmd
}

// vlansToClaim returns the request for the VLANs ids of a switch, with the
// members their SwitchVLANs declare, and what it says to the user. It refuses
// a switch whose switchlet does not report that it knows claims.
func vlansToClaim(ctx context.Context, c client.Reader, namespace, switchName string, ids []string) ([]api.SwitchCommandVLAN, string, error) {
	key, err := objectKey(ctx, c, namespace, switchName)
	if err != nil {
		return nil, "", err
	}
	sc := &api.SwitchConfig{}
	if err := c.Get(ctx, key, sc); err != nil {
		return nil, "", fmt.Errorf("read SwitchConfig %s: %w", key, err)
	}
	if sc.Status.Driver == nil || !slices.Contains(sc.Status.Driver.Capabilities, api.SwitchConfigCapabilityVLANClaim) {
		return nil, "", fmt.Errorf("the switchlet of %s does not report the capability %s: it predates claims, or runs without --switchlet-commands or --switchconfig-ownership-file; nothing was claimed", switchName, api.SwitchConfigCapabilityVLANClaim)
	}
	list := &api.SwitchVLANList{}
	if err := c.List(ctx, list); err != nil {
		return nil, "", fmt.Errorf("list SwitchVLANs: %w", err)
	}
	var out []api.SwitchCommandVLAN
	var summary strings.Builder
	for _, arg := range ids {
		id, err := strconv.ParseUint(arg, 10, 32)
		if err != nil || id < 1 || id > 4094 {
			return nil, "", fmt.Errorf("%q is not a VLAN ID (1-4094)", arg)
		}
		var found []*api.SwitchVLAN
		for i := range list.Items {
			if v := &list.Items[i]; v.Spec.SwitchRef.Name == switchName && uint64(v.Spec.VLANID) == id {
				found = append(found, v)
			}
		}
		if len(found) != 1 {
			return nil, "", fmt.Errorf("switch %s has %d SwitchVLANs for VLAN %d; a claim needs exactly one, which owns the VLAN then", switchName, len(found), id)
		}
		v := found[0]
		if v.DeletionTimestamp != nil || v.Spec.ManagementPolicy != api.VLANManagementPolicyManage {
			return nil, "", fmt.Errorf("SwitchVLAN %s does not manage VLAN %d (managementPolicy Observe, or it is being deleted); set managementPolicy: Manage and wait until it is Ready", v.Name, id)
		}
		item := api.SwitchCommandVLAN{VLANID: uint32(id), SwitchVLANUID: string(v.UID)}
		names := []string{}
		for _, m := range v.Spec.Members {
			item.Members = append(item.Members, api.SwitchCommandVLANMember(m))
			names = append(names, m.InterfaceName+" "+m.TaggingMode)
		}
		if len(names) == 0 {
			names = append(names, "no members")
		}
		out = append(out, item)
		fmt.Fprintf(&summary, "VLAN %d for SwitchVLAN %s (reconcilePolicy %s, deletionPolicy %s): %s\n", id, v.Name, v.Spec.ReconcilePolicy, v.Spec.DeletionPolicy, strings.Join(names, ", "))
	}
	return out, summary.String(), nil
}
