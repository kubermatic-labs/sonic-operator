// SPDX-License-Identifier: Apache-2.0

package kubectlsonic

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/switchcommand"
)

// ErrDifferences is returned by diff when the switch differs from its
// SwitchConfig; kubectl sonic then exits with 1, like kubectl diff.
var ErrDifferences = errors.New("the switch differs from its SwitchConfig")

// Options are the plugin's global settings.
type Options struct {
	Kubeconfig string
	Context    string
	Namespace  string
	// Client, when set, is used instead of one built from the kubeconfig.
	Client client.Client
	// PollInterval is how often a command's status is read. Default 1s.
	PollInterval time.Duration
	Out          io.Writer
	Now          func() time.Time
}

func (o *Options) client() (client.Client, error) {
	if o.Client != nil {
		return o.Client, nil
	}
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	rules.ExplicitPath = o.Kubeconfig
	cfg, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, &clientcmd.ConfigOverrides{CurrentContext: o.Context}).ClientConfig()
	if err != nil {
		return nil, err
	}
	cfg.UserAgent = "kubectl-sonic"
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		return nil, err
	}
	if err := api.AddToScheme(scheme); err != nil {
		return nil, err
	}
	return client.New(cfg, client.Options{Scheme: scheme})
}

// NewCommand returns the kubectl sonic command.
func NewCommand(o *Options) *cobra.Command {
	if o.Namespace == "" {
		o.Namespace = api.SwitchConfigNamespace
	}
	if o.PollInterval <= 0 {
		o.PollInterval = time.Second
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	root := &cobra.Command{
		Use:   "kubectl-sonic",
		Short: "Status, diff and one-off commands for SONiC switches managed by sonic-operator",
		Long: `kubectl sonic shows the status of SONiC switches and runs one-off commands on them.

Commands are written into the switch's SwitchCommand object in kube-apiserver;
the switch's switchlet runs them and writes the result to its status. RBAC on
SwitchCommand decides who may run commands, and the API audit log records who
did. The plugin never connects to a switch.`,
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.PersistentFlags().StringVar(&o.Kubeconfig, "kubeconfig", "", "Path to the kubeconfig file")
	root.PersistentFlags().StringVar(&o.Context, "context", "", "The kubeconfig context to use")
	root.PersistentFlags().StringVarP(&o.Namespace, "namespace", "n", o.Namespace, "Namespace of the SwitchConfigs and SwitchCommands")
	root.SetOut(o.out())
	root.AddCommand(statusCommand(o), diffCommand(o), runCommand(o), showCommand(o), rebootCommand(o), resultCommand(o), cancelCommand(o))
	return root
}

func (o *Options) out() io.Writer {
	if o.Out == nil {
		return io.Discard
	}
	return o.Out
}

func statusCommand(o *Options) *cobra.Command {
	return &cobra.Command{
		Use:   "status [SWITCH]",
		Short: "Show the fleet, or one switch",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := o.client()
			if err != nil {
				return err
			}
			if len(args) == 0 {
				return FleetStatus(cmd.Context(), c, o.Namespace, o.out())
			}
			return SwitchStatus(cmd.Context(), c, o.Namespace, args[0], o.out())
		},
	}
}

type runFlags struct {
	iface, vrf string
	timeout    time.Duration
	wait       time.Duration
	noWait     bool
}

func (f *runFlags) add(cmd *cobra.Command, args bool) {
	if args {
		cmd.Flags().StringVar(&f.iface, "interface", "", "Interface of ShowInterface, e.g. Ethernet0")
		cmd.Flags().StringVar(&f.vrf, "vrf", "", "VRF of ShowIPRoute")
	}
	cmd.Flags().DurationVar(&f.timeout, "timeout", switchcommand.DefaultTimeout, "Run time limit of the command on the switch (1s to 5m)")
	cmd.Flags().DurationVar(&f.wait, "wait", 0, "How long to wait for the result; default the timeout plus 30s")
	cmd.Flags().BoolVar(&f.noWait, "no-wait", false, "Issue the command and return without waiting for the result")
}

func (f *runFlags) request(o *Options, command api.SwitchCommandName) (api.SwitchCommandRequest, error) {
	if f.timeout < time.Second || f.timeout > switchcommand.MaxTimeout {
		return api.SwitchCommandRequest{}, fmt.Errorf("--timeout %s is outside 1s to %s", f.timeout, switchcommand.MaxTimeout)
	}
	return api.SwitchCommandRequest{ID: NewRequestID(o.Now()), Command: command, Interface: f.iface, VRF: f.vrf, TimeoutSeconds: int32(f.timeout / time.Second)}, nil
}

// execute issues req and, unless asked not to, waits for its result.
func (o *Options) execute(ctx context.Context, switchName string, req api.SwitchCommandRequest, f *runFlags) (*api.SwitchCommandStatus, error) {
	c, err := o.client()
	if err != nil {
		return nil, err
	}
	if _, err := Issue(ctx, c, o.Namespace, switchName, req); err != nil {
		return nil, err
	}
	if f.noWait {
		_, _ = fmt.Fprintf(o.out(), "request %s (%s) issued to %s\n", req.ID, req.Command, switchName)
		return nil, nil
	}
	wait := f.wait
	if wait <= 0 {
		wait = switchcommand.Timeout(&req) + 30*time.Second
	}
	return Wait(ctx, c, o.Namespace, switchName, req.ID, wait, o.PollInterval)
}

// printResult prints a finished request and returns an error unless it
// succeeded.
func printResult(out io.Writer, switchName string, st *api.SwitchCommandStatus) error {
	if st.Output != "" {
		_, _ = fmt.Fprint(out, st.Output)
		if !strings.HasSuffix(st.Output, "\n") {
			_, _ = fmt.Fprintln(out)
		}
	}
	if st.OutputTruncated {
		_, _ = fmt.Fprintf(out, "[output cut at %d of %d bytes]\n", len(st.Output), st.OutputBytes)
	}
	if st.Phase != api.SwitchCommandSucceeded {
		return fmt.Errorf("%s on %s: %s %s: %s", st.Command, switchName, st.Phase, st.Reason, st.Message)
	}
	return nil
}

func commandNames() []string {
	defs := switchcommand.Definitions()
	out := make([]string, 0, len(defs))
	for _, d := range defs {
		out = append(out, string(d.Name))
	}
	return out
}

func runCommand(o *Options) *cobra.Command {
	f := &runFlags{}
	var help strings.Builder
	for _, d := range switchcommand.Definitions() {
		fmt.Fprintf(&help, "  %-15s %s\n", d.Name, d.Help)
	}
	cmd := &cobra.Command{
		Use:       "run SWITCH COMMAND",
		Short:     "Run one command of the allowlist on a switch",
		Long:      "Run one command of the allowlist on a switch. Commands:\n" + help.String(),
		Args:      cobra.ExactArgs(2),
		ValidArgs: commandNames(),
		RunE: func(cmd *cobra.Command, args []string) error {
			req, err := f.request(o, api.SwitchCommandName(args[1]))
			if err != nil {
				return err
			}
			if req.Command == api.SwitchCommandReboot {
				return errors.New("use kubectl sonic reboot to reboot a switch")
			}
			st, err := o.execute(cmd.Context(), args[0], req, f)
			if err != nil || st == nil {
				return err
			}
			return printResult(o.out(), args[0], st)
		},
	}
	f.add(cmd, true)
	return cmd
}

// showAliases map kubectl sonic show's words to commands.
var showAliases = map[string]api.SwitchCommandName{
	"version":     api.SwitchCommandShowVersion,
	"interfaces":  api.SwitchCommandShowInterfaces,
	"interface":   api.SwitchCommandShowInterface,
	"ports":       api.SwitchCommandShowPorts,
	"bgp-summary": api.SwitchCommandShowBGPSummary,
	"ip-route":    api.SwitchCommandShowIPRoute,
}

func showCommand(o *Options) *cobra.Command {
	f := &runFlags{}
	cmd := &cobra.Command{
		Use:   "show SWITCH version|interfaces|interface NAME|ports|bgp-summary|ip-route",
		Short: "Run a read-only show command on a switch",
		Args:  cobra.RangeArgs(2, 3),
		RunE: func(cmd *cobra.Command, args []string) error {
			name, ok := showAliases[args[1]]
			if !ok {
				return fmt.Errorf("unknown show command %q", args[1])
			}
			if len(args) == 3 {
				if name != api.SwitchCommandShowInterface {
					return fmt.Errorf("show %s takes no argument", args[1])
				}
				f.iface = args[2]
			}
			req, err := f.request(o, name)
			if err != nil {
				return err
			}
			st, err := o.execute(cmd.Context(), args[0], req, f)
			if err != nil || st == nil {
				return err
			}
			return printResult(o.out(), args[0], st)
		},
	}
	f.add(cmd, true)
	return cmd
}

func diffCommand(o *Options) *cobra.Command {
	f := &runFlags{}
	var raw bool
	cmd := &cobra.Command{
		Use:   "diff SWITCH",
		Short: "Compare the switch's SwitchConfig with its running configuration",
		Long: `Compare the switch's SwitchConfig with its running configuration. The
switch translates its SwitchConfig and reads every entry back from the running
configuration; secret values are never shown. Exits with 1 when they differ.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			req, err := f.request(o, api.SwitchCommandDiff)
			if err != nil {
				return err
			}
			st, err := o.execute(cmd.Context(), args[0], req, f)
			if err != nil || st == nil {
				return err
			}
			if st.Phase != api.SwitchCommandSucceeded || raw {
				return printResult(o.out(), args[0], st)
			}
			rep, err := ParseDiff(st.Output)
			if err != nil {
				return err
			}
			PrintDiff(o.out(), rep)
			if !rep.InSync() {
				return ErrDifferences
			}
			return nil
		},
	}
	f.add(cmd, false)
	cmd.Flags().BoolVar(&raw, "raw", false, "Print the switch's diff report as JSON")
	return cmd
}

func rebootCommand(o *Options) *cobra.Command {
	f := &runFlags{}
	var yes bool
	cmd := &cobra.Command{
		Use:   "reboot SWITCH --yes",
		Short: "Cold-reboot a switch (needs the write ceiling group reboot on the switch)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !yes {
				return errors.New("rebooting interrupts traffic through the switch; repeat with --yes")
			}
			req, err := f.request(o, api.SwitchCommandReboot)
			if err != nil {
				return err
			}
			st, err := o.execute(cmd.Context(), args[0], req, f)
			if err != nil || st == nil {
				return err
			}
			return printResult(o.out(), args[0], st)
		},
	}
	f.add(cmd, false)
	cmd.Flags().BoolVar(&yes, "yes", false, "Confirm the reboot")
	return cmd
}

func resultCommand(o *Options) *cobra.Command {
	return &cobra.Command{
		Use:   "result SWITCH",
		Short: "Print the result of the switch's last command",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := o.client()
			if err != nil {
				return err
			}
			sc := &api.SwitchCommand{}
			if err := c.Get(cmd.Context(), client.ObjectKey{Namespace: o.Namespace, Name: args[0]}, sc); err != nil {
				return err
			}
			if sc.Status.RequestID == "" {
				return fmt.Errorf("switch %s has not reported a command", args[0])
			}
			_, _ = fmt.Fprintf(o.out(), "# request %s %s: %s %s\n", sc.Status.RequestID, sc.Status.Command, sc.Status.Phase, sc.Status.Reason)
			return printResult(o.out(), args[0], &sc.Status)
		},
	}
}

func cancelCommand(o *Options) *cobra.Command {
	return &cobra.Command{
		Use:   "cancel SWITCH",
		Short: "Remove the pending request; a request the switch started runs to its end",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := o.client()
			if err != nil {
				return err
			}
			id, err := Cancel(cmd.Context(), c, o.Namespace, args[0])
			if err != nil {
				return err
			}
			if id == "" {
				_, _ = fmt.Fprintf(o.out(), "%s has no pending request\n", args[0])
				return nil
			}
			_, _ = fmt.Fprintf(o.out(), "request %s removed from %s\n", id, args[0])
			return nil
		},
	}
}
