// SPDX-License-Identifier: Apache-2.0

package kubectlsonic

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"net/url"
	"os"
	"os/signal"
	"path"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// ErrRequirementNotMet is returned by preflight when a required cluster
// requirement is not met; kubectl sonic then exits with 1.
var ErrRequirementNotMet = errors.New("the cluster does not meet every required cluster requirement")

// ErrRequirementNotChecked is returned by preflight when no required
// requirement was found unmet, but at least one could not be checked. It is
// not a pass: kubectl sonic exits with 2, like on any other error.
var ErrRequirementNotChecked = errors.New("not every required cluster requirement was checked")

// requirementState is what preflight knows about a requirement.
type requirementState string

const (
	requirementMet        requirementState = "MET"
	requirementNotMet     requirementState = "NOT MET"
	requirementNotChecked requirementState = "NOT CHECKED"
)

// finding is the result of one check: what was found, and what to do about
// it (empty if nothing).
type finding struct {
	state requirementState
	found string
	do    string
}

func met(found string) finding        { return finding{state: requirementMet, found: found} }
func notMet(found, do string) finding { return finding{state: requirementNotMet, found: found, do: do} }
func notChecked(found, do string) finding {
	return finding{state: requirementNotChecked, found: found, do: do}
}

// unreadable is the finding for something preflight could not read: it is
// never a pass, whatever the reason.
func unreadable(what string, err error) finding {
	if apierrors.IsForbidden(err) || apierrors.IsUnauthorized(err) {
		return notChecked(fmt.Sprintf("no permission: %s: %v", what, err), "run preflight as a user who may do this, for example a cluster administrator")
	}
	return notChecked(fmt.Sprintf("%s: %v", what, err), "fix the error and run preflight again")
}

const (
	// preflightRequestTimeout bounds each request to the cluster.
	preflightRequestTimeout = 30 * time.Second
	// switchPriorityLevel is the priority level of config/switch-access.
	switchPriorityLevel = "sonic-operator-switches"
	// switchesPerSeat is how many idle switches one seat serves: each sends
	// two requests every 10 seconds to renew its Lease, and a request holds
	// its seat for 200 ms, which is assumed here as a slow average.
	switchesPerSeat = 25
	// subjectRestrictionPlugin is the admission plugin that refuses
	// certificates for system:masters.
	subjectRestrictionPlugin = "CertificateSubjectRestriction"
)

// defaultAuthenticatedRoles are the ClusterRoles Kubernetes binds to
// system:authenticated.
var defaultAuthenticatedRoles = []string{"system:basic-user", "system:discovery", "system:public-info-viewer"}

type preflightFlags struct {
	signTest  bool
	switches  int
	apiServer string
	caFile    string
}

// preflight runs the checks. The fields after flags are replaced in tests.
type preflight struct {
	kube     kubernetes.Interface
	flags    preflightFlags
	out      io.Writer
	interval time.Duration
	// signingTimeout is how long the signer gets to issue the certificate.
	signingTimeout time.Duration
	// cleanupTimeout bounds the deletion of the test request.
	cleanupTimeout time.Duration
	// settle is how long the test request must stay absent when it is
	// unknown whether kube-apiserver created it.
	settle  time.Duration
	metrics func(ctx context.Context) (io.ReadCloser, error)
	dial    func(ctx context.Context, network, address string) (net.Conn, error)
}

func newPreflight(kube kubernetes.Interface, f preflightFlags, out io.Writer, interval time.Duration) *preflight {
	return &preflight{
		kube: kube, flags: f, out: out, interval: interval,
		signingTimeout: time.Minute, cleanupTimeout: 30 * time.Second, settle: 5 * time.Second,
		metrics: func(ctx context.Context) (io.ReadCloser, error) {
			return kube.Discovery().RESTClient().Get().AbsPath("/metrics").Stream(ctx)
		},
		dial: (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
	}
}

func preflightCommand(o *Options) *cobra.Command {
	var f preflightFlags
	cmd := &cobra.Command{
		Use:   "preflight",
		Short: "Check the cluster requirements before the first switch enrolls",
		Long: `Check the cluster requirements before the first switch enrolls, and report
each one as MET, NOT MET or NOT CHECKED, with what was found and what to do.
A requirement you have no permission to check is NOT CHECKED.

Preflight only reads, except with --sign-test-certificate: that creates and
approves one CertificateSigningRequest for a user without permissions of its
own, and deletes it again, also when the check fails or is interrupted. The
private key stays in memory, and neither it nor the certificate is printed.

Exits with 0 when every required requirement is met, with 1 when one is not
met, and with 2 when none is known to be unmet but one was not checked, or on
any other error. Without --sign-test-certificate signing is not checked, so
the exit code is never 0. --switches and --enrollment-apiserver-url make their
requirements required.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if cmd.Flags().Changed("switches") && f.switches < 1 {
				return errors.New("--switches must be at least 1")
			}
			if f.caFile != "" && f.apiServer == "" {
				return errors.New("--enrollment-apiserver-ca-file needs --enrollment-apiserver-url")
			}
			cfg, err := o.restConfig()
			if err != nil {
				return err
			}
			cfg.Timeout = preflightRequestTimeout
			kube, err := kubernetes.NewForConfig(cfg)
			if err != nil {
				return err
			}
			return newPreflight(kube, f, o.out(), o.PollInterval).run(cmd.Context())
		},
	}
	cmd.Flags().BoolVar(&f.signTest, "sign-test-certificate", false,
		"Check signing: create and approve a CertificateSigningRequest for a user without permissions, and delete it again")
	cmd.Flags().IntVar(&f.switches, "switches", 0, "Number of switches that the seats of the switch priority level must fit")
	cmd.Flags().StringVar(&f.apiServer, "enrollment-apiserver-url", "",
		"The manager's --enrollment-apiserver-url: check that its host is in the serving certificate. Connects to it from this machine")
	cmd.Flags().StringVar(&f.caFile, "enrollment-apiserver-ca-file", "",
		"The manager's --enrollment-apiserver-ca-file. Default: the cluster's own CA, from the ConfigMap kube-root-ca.crt")
	return cmd
}

// run makes every check, prints the report and returns nil only if every
// required requirement is met and nothing is left in the cluster.
func (p *preflight) run(ctx context.Context) error {
	// A signal must not end the process while the test request of
	// checkSigning exists; main handles only an interrupt.
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	var leftover error
	checks := []struct {
		title    string
		required bool
		check    func(context.Context) finding
	}{
		{"The cluster signs kubernetes.io/kube-apiserver-client certificates for 30 days", true, func(ctx context.Context) finding {
			var f finding
			f, leftover = p.checkSigning(ctx)
			return f
		}},
		{"The admission plugin " + subjectRestrictionPlugin + " is enabled", true, p.checkSubjectRestriction},
		{"system:authenticated has only the default bindings", true, p.checkBindings},
		{"The seats of the priority level " + switchPriorityLevel + " fit the number of switches", p.flags.switches > 0, p.checkSeats},
		{"The API address for switches is in the serving certificate", p.flags.apiServer != "", p.checkAPIAddress},
		{"The API endpoint for switches ends connections after a maximum age", false, func(context.Context) finding {
			return notChecked("a client cannot see this, and kube-apiserver has no setting for it",
				"check the proxy or load balancer in front of kube-apiserver; a limit such as 15 minutes ends watches that a revoked switch still holds")
		}},
	}
	findings := make([]finding, len(checks))
	for i, c := range checks {
		if ctx.Err() != nil {
			findings[i] = notChecked("interrupted", "run preflight again")
			continue
		}
		findings[i] = c.check(ctx)
	}

	count := map[requirementState]int{}
	var result error
	for i, c := range checks {
		f := findings[i]
		count[f.state]++
		kind := "optional"
		if c.required {
			kind = "required"
			switch {
			case f.state == requirementNotMet:
				result = ErrRequirementNotMet
			case f.state == requirementNotChecked && result == nil:
				result = ErrRequirementNotChecked
			}
		}
		_, _ = fmt.Fprintf(p.out, "%-11s  %s (%s)\n", f.state, c.title, kind)
		_, _ = fmt.Fprintf(p.out, "             found: %s\n", EscapeLine(f.found))
		if f.do != "" {
			_, _ = fmt.Fprintf(p.out, "             to do: %s\n", EscapeLine(f.do))
		}
	}
	_, _ = fmt.Fprintf(p.out, "\n%d met, %d not met, %d not checked\n",
		count[requirementMet], count[requirementNotMet], count[requirementNotChecked])
	if result != nil && leftover != nil {
		return fmt.Errorf("%w; %w", result, leftover)
	}
	return errors.Join(result, leftover)
}

// checkSubjectRestriction reads the flags of the kube-apiserver pods, which
// clusters that run them as (static) pods show.
func (p *preflight) checkSubjectRestriction(ctx context.Context) finding {
	const do = "check that --disable-admission-plugins of kube-apiserver does not list " + subjectRestrictionPlugin +
		", or ask the provider of the control plane; it is enabled by default"
	pods, err := p.kube.CoreV1().Pods(metav1.NamespaceSystem).List(ctx, metav1.ListOptions{LabelSelector: "component=kube-apiserver"})
	if err != nil {
		f := unreadable("listing the kube-apiserver pods in kube-system", err)
		f.do += "; or " + do
		return f
	}
	if len(pods.Items) == 0 {
		return notChecked("no pods with the label component=kube-apiserver in kube-system, so the flags of kube-apiserver are not visible", do)
	}
	var names, disabled, unknown []string
	for i := range pods.Items {
		pod := &pods.Items[i]
		names = append(names, pod.Name)
		plugins, ok := disabledAdmissionPlugins(pod)
		switch {
		case slices.Contains(plugins, subjectRestrictionPlugin):
			disabled = append(disabled, pod.Name)
		case !ok:
			unknown = append(unknown, pod.Name)
		}
	}
	switch {
	case len(disabled) > 0:
		return notMet("--disable-admission-plugins lists it in "+strings.Join(disabled, ", "),
			"remove "+subjectRestrictionPlugin+" from --disable-admission-plugins of every kube-apiserver")
	case len(unknown) > 0:
		return notChecked("the flags of kube-apiserver cannot be read from "+strings.Join(unknown, ", "), do)
	}
	return met("--disable-admission-plugins does not list it in " + strings.Join(names, ", "))
}

// disabledAdmissionPlugins returns the values of --disable-admission-plugins
// of a kube-apiserver pod. ok is false if the pod does not show its flags: no
// container runs kube-apiserver directly, or the value is a variable.
func disabledAdmissionPlugins(pod *corev1.Pod) (plugins []string, ok bool) {
	for _, c := range pod.Spec.Containers {
		argv := append(slices.Clone(c.Command), c.Args...)
		start := slices.IndexFunc(argv, func(a string) bool { return path.Base(a) == "kube-apiserver" })
		if start < 0 {
			continue
		}
		ok = true
		argv = argv[start+1:]
		for i, a := range argv {
			name, value, hasValue := strings.Cut(a, "=")
			// Kubernetes components accept _ for - in flag names.
			if strings.ReplaceAll(name, "_", "-") != "--disable-admission-plugins" {
				continue
			}
			if !hasValue && i+1 < len(argv) {
				value = argv[i+1]
			}
			if strings.Contains(value, "$(") {
				return plugins, false
			}
			for v := range strings.SplitSeq(value, ",") {
				plugins = append(plugins, strings.Trim(strings.TrimSpace(v), `"`))
			}
		}
	}
	return plugins, ok
}

// checkBindings names every binding of system:authenticated to a role other
// than the three Kubernetes defaults.
func (p *preflight) checkBindings(ctx context.Context) finding {
	var extra []string
	add := func(kind, namespace, name string, ref rbacv1.RoleRef, subjects []rbacv1.Subject) {
		bound := slices.ContainsFunc(subjects, func(s rbacv1.Subject) bool {
			return s.Kind == rbacv1.GroupKind && s.Name == "system:authenticated"
		})
		if !bound || (ref.Kind == "ClusterRole" && slices.Contains(defaultAuthenticatedRoles, ref.Name)) {
			return
		}
		if namespace != "" {
			name = namespace + "/" + name
		}
		extra = append(extra, fmt.Sprintf("%s %s -> %s %s", kind, name, ref.Kind, ref.Name))
	}
	crbs, clusterErr := p.kube.RbacV1().ClusterRoleBindings().List(ctx, metav1.ListOptions{})
	if clusterErr == nil {
		for _, b := range crbs.Items {
			add("ClusterRoleBinding", "", b.Name, b.RoleRef, b.Subjects)
		}
	}
	rbs, err := p.kube.RbacV1().RoleBindings(metav1.NamespaceAll).List(ctx, metav1.ListOptions{})
	if err == nil {
		for _, b := range rbs.Items {
			add("RoleBinding", b.Namespace, b.Name, b.RoleRef, b.Subjects)
		}
	}
	readErr := errors.Join(clusterErr, err)
	if len(extra) > 0 {
		found := strings.Join(extra, "; ")
		if readErr != nil {
			found += fmt.Sprintf(" (incomplete: %v)", readErr)
		}
		return notMet(found, "remove system:authenticated from these bindings, or bind the users who need them by name; a revoked switch keeps whatever this group may do")
	}
	if clusterErr != nil {
		return unreadable("listing ClusterRoleBindings", clusterErr)
	}
	if err != nil {
		return unreadable("listing the RoleBindings of all namespaces", err)
	}
	return met("no bindings to roles other than " + strings.Join(defaultAuthenticatedRoles, ", "))
}

// checkSeats compares the seats of the switch priority level with the
// request rate of idle switches.
func (p *preflight) checkSeats(ctx context.Context) finding {
	if p.flags.switches == 0 {
		return notChecked("the number of switches is not known", "repeat with --switches NUMBER, once config/switch-access is applied")
	}
	body, err := p.metrics(ctx)
	if err != nil {
		return unreadable("reading /metrics of kube-apiserver", err)
	}
	defer func() { _ = body.Close() }()
	seats, ok, err := nominalSeats(body)
	if err != nil {
		return unreadable("reading /metrics of kube-apiserver", err)
	}
	if !ok {
		return notChecked("kube-apiserver reports no seats for the priority level "+switchPriorityLevel,
			"apply config/switch-access and run preflight again")
	}
	perSecond := float64(p.flags.switches) / 5
	found := fmt.Sprintf("%d seats in the kube-apiserver replica that answered; %d switches send about %.1f requests per second to renew their Leases, "+
		"which fits while a request takes less than %.0f ms on average (preflight asks for 200 ms; reconnects after an outage need more)",
		seats, p.flags.switches, perSecond, float64(seats)*1000/perSecond)
	if seats*switchesPerSeat < p.flags.switches {
		return notMet(found, fmt.Sprintf("raise nominalConcurrencyShares in config/switch-access/prioritylevel.yaml until the level has at least %d seats",
			(p.flags.switches+switchesPerSeat-1)/switchesPerSeat))
	}
	return met(found)
}

// nominalSeats finds the seats of the switch priority level in
// kube-apiserver's metrics.
func nominalSeats(r io.Reader) (seats int, ok bool, err error) {
	const prefix = `apiserver_flowcontrol_nominal_limit_seats{priority_level="` + switchPriorityLevel + `"} `
	s := bufio.NewScanner(r)
	s.Buffer(nil, 1<<20)
	for s.Scan() {
		if v, found := strings.CutPrefix(s.Text(), prefix); found {
			f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
			if err != nil {
				return 0, false, fmt.Errorf("unexpected number of seats: %w", err)
			}
			return int(f), true, nil
		}
	}
	return 0, false, s.Err()
}

// checkAPIAddress connects to the address switches get and verifies its
// serving certificate the way a switch does: by name, against the CA the
// manager puts into the bootstrap.
func (p *preflight) checkAPIAddress(ctx context.Context) finding {
	if p.flags.apiServer == "" {
		return notChecked("the address is not known", "repeat with --enrollment-apiserver-url URL, the value for the manager's flag of that name")
	}
	// The URL is never printed: it may carry a password.
	u, err := url.Parse(p.flags.apiServer)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil {
		return notMet("the value of --enrollment-apiserver-url is not an https URL without user information",
			"use a URL such as https://api.example.com:6443")
	}
	host, port := u.Hostname(), u.Port()
	if port == "" {
		port = "443"
	}
	var ca []byte
	if p.flags.caFile != "" {
		if ca, err = os.ReadFile(p.flags.caFile); err != nil {
			return unreadable("reading --enrollment-apiserver-ca-file", err)
		}
	} else {
		cm, err := p.kube.CoreV1().ConfigMaps(metav1.NamespaceDefault).Get(ctx, "kube-root-ca.crt", metav1.GetOptions{})
		if err != nil {
			f := unreadable("reading the cluster's CA from the ConfigMap default/kube-root-ca.crt", err)
			f.do += "; or pass the CA with --enrollment-apiserver-ca-file"
			return f
		}
		ca = []byte(cm.Data["ca.crt"])
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		return notChecked("the CA bundle contains no PEM certificate", "pass the CA with --enrollment-apiserver-ca-file")
	}

	address := net.JoinHostPort(host, port)
	unreachable := func(err error) finding {
		return notChecked(fmt.Sprintf("no serving certificate from %s: %v", address, err),
			"run preflight from a machine that resolves and reaches the address like the switches do")
	}
	ctx, cancel := context.WithTimeout(ctx, preflightRequestTimeout)
	defer cancel()
	raw, err := p.dial(ctx, "tcp", address)
	if err != nil {
		return unreachable(err)
	}
	defer func() { _ = raw.Close() }()
	err = tls.Client(raw, &tls.Config{RootCAs: pool, ServerName: host, MinVersion: tls.VersionTLS12}).HandshakeContext(ctx)
	var (
		verification *tls.CertificateVerificationError
		wrongName    x509.HostnameError
	)
	switch {
	case err == nil:
		f := met(fmt.Sprintf("%s is in the serving certificate of %s; whether the switches resolve and reach it cannot be checked from here", host, address))
		if _, err := netip.ParseAddr(host); err == nil {
			f.found = host + " is an IP address; " + f.found
			f.do = "nothing is required; a DNS name in the serving certificate is recommended, because a proxy or more control-plane nodes can then be added without running ZTP on every switch again"
		}
		return f
	case errors.As(err, &wrongName):
		names := "no DNS names or IP addresses"
		if c := wrongName.Certificate; c != nil && len(c.DNSNames)+len(c.IPAddresses) > 0 {
			all := slices.Clone(c.DNSNames)
			for _, ip := range c.IPAddresses {
				all = append(all, ip.String())
			}
			names = "only " + strings.Join(all, ", ")
		}
		return notMet(fmt.Sprintf("the serving certificate of %s does not have the name or address %s; it has %s", address, host, names),
			"add it to the serving certificate of kube-apiserver (on kubeadm: apiServer.certSANs), or use a name or address it has")
	case errors.As(err, &verification):
		return notMet(fmt.Sprintf("the serving certificate of %s does not verify against the CA that switches get: %v", address, verification.Err),
			"pass the CA that signed it as --enrollment-apiserver-ca-file, here and to the manager, or fix the certificate")
	}
	return unreachable(err)
}
