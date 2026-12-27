// SPDX-License-Identifier: Apache-2.0

package kubectlsonic

import (
	"errors"

	"github.com/spf13/cobra"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/switchcommand"
)

func releaseCommand(o *Options) *cobra.Command {
	f := &runFlags{}
	var yes bool
	cmd := &cobra.Command{
		Use:   "release SWITCH CLAIM... --yes",
		Short: "End the operator's ownership of dropped configuration that the switch kept",
		Long: `End the operator's ownership of configuration that the switch's SwitchConfig
no longer wants and that the switch did not delete (condition Configured,
reason DeleteBlocked). The condition and kubectl sonic diff name the claims,
KIND/OWNER; each has to be named exactly. All of them are released, or none.

The configuration is not deleted: it stays on the switch, running and saved,
and the operator treats it as foreign from then on. Remove it by hand if it is
not wanted. The switch refuses a claim that its current generation still
wants, a release while a SwitchConfig transaction is in flight, and kinds
outside its write ceiling.`,
		Args: cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !yes {
				return errors.New("the operator neither changes nor deletes released configuration any more, and it stays on the switch; repeat with --yes")
			}
			req, err := f.request(o, api.SwitchCommandReleaseClaims)
			if err != nil {
				return err
			}
			req.Claims = args[1:]
			if _, err := switchcommand.Validate(&req); err != nil {
				return err
			}
			st, err := o.execute(cmd.Context(), args[0], req, f)
			if err != nil || st == nil {
				return err
			}
			return o.printResult(args[0], st)
		},
	}
	f.add(cmd, false)
	cmd.Flags().BoolVar(&yes, "yes", false, "Confirm the release")
	return cmd
}
