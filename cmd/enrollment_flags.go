// SPDX-License-Identifier: Apache-2.0

package main

import (
	"flag"
	"fmt"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/kubermatic-labs/sonic-operator/internal/enrollment"
	"github.com/kubermatic-labs/sonic-operator/internal/ztp"
)

// enrollmentFlags configures switch enrollment (--enable-enrollment).
type enrollmentFlags struct {
	enabled           bool
	namespace         string
	window            time.Duration
	certLifetime      time.Duration
	apiServer         string
	apiServerCAFile   string
	serverURL         string
	serverCAFile      string
	switchletURL      string
	switchletDigest   string
	switchletKeyFile  string
	watchdogURL       string
	watchdogDigest    string
	supervisorURL     string
	supervisorDigest  string
	switchletCeiling  string
	switchletCommands bool
	readFile          func(string) ([]byte, error)

	csrApprover         bool
	enrollmentRequester string

	ratePerSource      float64
	ratePerSourceBurst int
	rateGlobal         float64
	rateGlobalBurst    int
}

func (f *enrollmentFlags) bind(fs *flag.FlagSet) {
	fs.BoolVar(&f.enabled, "enable-enrollment", false,
		"Enroll switches with single-use join tokens. A Switch with spec.provisioningGeneration > 0 gets a provisioning window; "+
			"generated ZTP scripts carry a join token, and the provisioning server redeems it at /enroll for a CertificateSigningRequest, "+
			"which it can create but never approve. Requires the namespace from config/enrollment.")
	fs.StringVar(&f.namespace, "enrollment-namespace", enrollment.DefaultNamespace, "Namespace of the hashed join token Secrets.")
	fs.DurationVar(&f.window, "provisioning-window", enrollment.DefaultWindow, "How long a provisioning window stays open after spec.provisioningGeneration or spec.enrollment.reopenWindow changes.")
	fs.DurationVar(&f.certLifetime, "enrollment-certificate-lifetime", enrollment.CertificateLifetime,
		"Lifetime the provisioning server asks for in enrollment requests, from 10m to 720h. Renewals ask for the lifetime of the certificate they replace, "+
			"so this sets the lifetime of a switch's certificates from enrollment on. Shorten it only to exercise rotation, for example in a lab.")
	fs.StringVar(&f.apiServer, "enrollment-apiserver-url", "", "kube-apiserver https URL as switches reach it, written into the enrollment bootstrap. Required with --enable-enrollment.")
	fs.StringVar(&f.apiServerCAFile, "enrollment-apiserver-ca-file", "", "PEM CA bundle that verifies --enrollment-apiserver-url. Defaults to the CA of the manager's own kube-apiserver connection.")
	fs.StringVar(&f.serverURL, "enrollment-server-url", "", "Base URL of the provisioning server as switches reach it. Defaults to the scheme and host of each ZTP request.")
	fs.StringVar(&f.serverCAFile, "enrollment-server-ca-file", "", "PEM CA bundle that verifies --enrollment-server-url, for a certificate of a private CA. Requires that flag with an https URL. Written into the enrollment bootstrap: "+
		"the switchlet then trusts only this bundle for enrollment, and the generated ZTP script trusts it in addition to the switch's system trust store when it downloads the artifacts. "+
		"It is not used for kube-apiserver. Defaults to the switch's system trust store.")
	fs.StringVar(&f.switchletURL, "switchlet-artifact-url", "", "Download URL (http or https) of the switchlet binary (cmd/switchlet). The generated ZTP script then installs it, and the rollback watchdog, on every enrolling Switch. "+
		"Requires --switchlet-artifact-digest, --watchdog-artifact-url and --watchdog-artifact-digest.")
	fs.StringVar(&f.switchletDigest, "switchlet-artifact-digest", "", "Digest (sha256:<hex>) of the switchlet binary. The script installs nothing whose digest differs.")
	fs.StringVar(&f.switchletKeyFile, "switchlet-artifact-signing-key-file", "", "PEM public key that verifies the switchlet artifact signature, written into the enrollment bootstrap.")
	fs.StringVar(&f.watchdogURL, "watchdog-artifact-url", "", "Download URL (http or https) of the rollback watchdog binary (cmd/host-recovery), without which a switchlet refuses to apply. Set together with --switchlet-artifact-url.")
	fs.StringVar(&f.watchdogDigest, "watchdog-artifact-digest", "", "Digest (sha256:<hex>) of the rollback watchdog binary. The script installs nothing whose digest differs.")
	fs.StringVar(&f.supervisorURL, "supervisor-artifact-url", "", "Download URL (http or https) of the artifact supervisor binary (cmd/artifact-supervisor). The generated ZTP script then installs it with the switchlet, "+
		"with a policy under which the switch takes any switchlet release that its SwitchArtifact declares (see --allow-switchlet-upgrades). Needs --switchlet-artifact-url. Off by default.")
	fs.StringVar(&f.supervisorDigest, "supervisor-artifact-digest", "", "Digest (sha256:<hex>) of the artifact supervisor binary. The script installs nothing whose digest differs.")
	fs.StringVar(&f.switchletCeiling, "switchlet-write-ceiling", ztp.DefaultSwitchletWriteCeiling, "Local write ceiling (--write-ceiling) of the switchlets the generated ZTP script installs: base,network and optionally traffic-policy, redundancy, breakout, host and reboot.")
	fs.BoolVar(&f.switchletCommands, "switchlet-commands", false, "Install the switchlets with --switchlet-commands: each runs the requests of its switch's SwitchCommand (kubectl sonic show, diff, run, release and reboot). "+
		"Reboot also needs the group reboot in --switchlet-write-ceiling. Needs --switchlet-artifact-url. Off by default.")
	fs.Float64Var(&f.ratePerSource, "enrollment-rate-per-source", enrollment.DefaultRatePerSource,
		"Requests per second that /ztp and the enrollment endpoints accept from one source address, with --enable-enrollment. "+
			"Switches behind one source NAT share this limit; raise it (and the burst) for them.")
	fs.IntVar(&f.ratePerSourceBurst, "enrollment-rate-per-source-burst", enrollment.DefaultRatePerSourceBurst,
		"Requests one source address may send at once before --enrollment-rate-per-source applies.")
	fs.Float64Var(&f.rateGlobal, "enrollment-rate-global", enrollment.DefaultRateGlobal,
		"Requests per second that /ztp and the enrollment endpoints accept from all sources together, with --enable-enrollment.")
	fs.IntVar(&f.rateGlobalBurst, "enrollment-rate-global-burst", enrollment.DefaultRateGlobalBurst,
		"Requests all sources together may send at once before --enrollment-rate-global applies.")
	fs.BoolVar(&f.csrApprover, "enable-csr-approver", false,
		"Run this process as the CSR approver and nothing else: approve switch client certificates and write per-switch RBAC in the sonic-switches namespace. "+
			"Enrollment requests are approved only inside an open provisioning window (or by an operator with spec.enrollment.approval: Manual), renewals only for the "+
			"requester's own identity while its RoleBinding exists. Bumping spec.provisioningGeneration or deleting the Switch removes the RoleBinding. "+
			"The approver must run under its own identity, never in the process that runs enrollment or the provisioning server: it refuses to start with "+
			"--enable-enrollment, --http-server-address or any other controller flag, or if its identity can create CertificateSigningRequests. "+
			"Requires --csr-approver-enrollment-requester and the Deployment and RBAC from config/switch-access.")
	fs.StringVar(&f.enrollmentRequester, "csr-approver-enrollment-requester", "",
		"User name of the provisioning server (the manager running with --enable-enrollment), the only creator of enrollment requests the approver accepts, "+
			"e.g. system:serviceaccount:sonic-operator-system:sonic-operator-controller-manager. Required with --enable-csr-approver; it must not be the approver's own user name.")
}

// rateLimit returns the rate limit of /ztp and the enrollment endpoints.
// Zero or negative values are refused rather than taken as the defaults.
func (f *enrollmentFlags) rateLimit() (enrollment.RateLimit, error) {
	if f.ratePerSource <= 0 || f.ratePerSourceBurst <= 0 || f.rateGlobal <= 0 || f.rateGlobalBurst <= 0 {
		return enrollment.RateLimit{}, fmt.Errorf("--enrollment-rate-per-source, --enrollment-rate-per-source-burst, --enrollment-rate-global and --enrollment-rate-global-burst must be positive")
	}
	return enrollment.RateLimit{
		PerSource: f.ratePerSource, PerSourceBurst: f.ratePerSourceBurst,
		Global: f.rateGlobal, GlobalBurst: f.rateGlobalBurst,
	}, nil
}

// validateApprover checks the CSR approver flags. The approver can get
// client certificates signed; the provisioning server creates certificate
// requests for unauthenticated callers. They must never share a process or
// an identity, so the approver refuses to start next to anything else.
// There is deliberately no flag to override this.
func (f *enrollmentFlags) validateApprover(httpServerRequested bool, otherFeatures []string) error {
	if !f.csrApprover {
		return nil
	}
	if f.enabled {
		return fmt.Errorf("--enable-csr-approver cannot be combined with --enable-enrollment: the approver must run in a process of its own, under an identity that cannot create CertificateSigningRequests (config/switch-access)")
	}
	if httpServerRequested {
		return fmt.Errorf("--enable-csr-approver cannot be combined with --http-server-address: the approver must never run next to the provisioning server")
	}
	if len(otherFeatures) > 0 {
		slices.Sort(otherFeatures)
		return fmt.Errorf("--enable-csr-approver runs only the approver and cannot be combined with %s", strings.Join(otherFeatures, ", "))
	}
	if f.enrollmentRequester == "" {
		return fmt.Errorf("--enable-csr-approver requires --csr-approver-enrollment-requester, the provisioning server's user name")
	}
	return nil
}

// ztpOptions validates the flags and returns the generated-ZTP enrollment options.
func (f *enrollmentFlags) ztpOptions(issuer ztp.TokenIssuer, restCAData []byte, restCAFile string) (*ztp.EnrollmentOptions, error) {
	read := f.readFile
	if read == nil {
		read = os.ReadFile
	}
	if f.apiServer == "" {
		return nil, fmt.Errorf("--enable-enrollment requires --enrollment-apiserver-url")
	}
	ca := restCAData
	var err error
	switch {
	case f.apiServerCAFile != "":
		ca, err = read(f.apiServerCAFile)
	case len(ca) == 0 && restCAFile != "":
		ca, err = read(restCAFile)
	}
	if err != nil {
		return nil, fmt.Errorf("reading API server CA bundle: %w", err)
	}
	if err := enrollment.ValidateAPIServer(f.apiServer, ca); err != nil {
		return nil, err
	}
	opts := &ztp.EnrollmentOptions{Issuer: issuer, APIServer: f.apiServer, APIServerCABundle: ca, ServerURL: f.serverURL}
	if opts.ServerCABundle, err = f.serverCABundle(read); err != nil {
		return nil, err
	}
	if f.switchletDigest != "" || f.switchletURL != "" || f.switchletKeyFile != "" {
		artifact := &enrollment.SwitchletArtifact{URL: f.switchletURL, Digest: f.switchletDigest}
		if f.switchletKeyFile != "" {
			key, err := read(f.switchletKeyFile)
			if err != nil {
				return nil, fmt.Errorf("reading switchlet signing key: %w", err)
			}
			artifact.SigningKey = string(key)
		}
		if err := artifact.Validate(); err != nil {
			return nil, err
		}
		opts.Switchlet = artifact
	}
	if opts.Install, err = f.switchletInstall(); err != nil {
		return nil, err
	}
	return opts, nil
}

// serverCABundle returns the checked content of --enrollment-server-ca-file,
// or nil without that flag.
func (f *enrollmentFlags) serverCABundle(read func(string) ([]byte, error)) ([]byte, error) {
	if f.serverCAFile == "" {
		return nil, nil
	}
	if u, err := url.Parse(f.serverURL); err != nil || u.Scheme != "https" || u.Host == "" {
		return nil, fmt.Errorf("--enrollment-server-ca-file requires --enrollment-server-url with an https URL: the bundle verifies that server")
	}
	ca, err := read(f.serverCAFile)
	if err != nil {
		return nil, fmt.Errorf("reading --enrollment-server-ca-file: %w", err)
	}
	if _, err := enrollment.ParseCABundle(ca); err != nil {
		return nil, fmt.Errorf("--enrollment-server-ca-file %s: %w", f.serverCAFile, err)
	}
	return ca, nil
}

// switchletInstall returns what the generated ZTP script installs, or nil
// without a switchlet URL. A switchlet without its watchdog refuses to apply,
// so one artifact without the other is refused.
func (f *enrollmentFlags) switchletInstall() (*ztp.SwitchletInstall, error) {
	if (f.supervisorURL == "") != (f.supervisorDigest == "") || (f.supervisorURL != "" && f.switchletURL == "") {
		return nil, fmt.Errorf("--supervisor-artifact-url and --supervisor-artifact-digest must be set together, and with --switchlet-artifact-url: the supervisor upgrades the switchlet that the ZTP script installs")
	}
	if f.switchletCommands && f.switchletURL == "" {
		return nil, fmt.Errorf("--switchlet-commands needs --switchlet-artifact-url: it is a setting of the switchlet that the ZTP script installs")
	}
	if f.switchletURL == "" && f.watchdogURL == "" && f.watchdogDigest == "" {
		return nil, nil
	}
	if f.switchletURL == "" || f.watchdogURL == "" || f.watchdogDigest == "" {
		return nil, fmt.Errorf("--switchlet-artifact-url, --switchlet-artifact-digest, --watchdog-artifact-url and --watchdog-artifact-digest must be set together: a switchlet refuses to apply without the rollback watchdog")
	}
	install := &ztp.SwitchletInstall{
		Switchlet:    enrollment.SwitchletArtifact{URL: f.switchletURL, Digest: f.switchletDigest},
		Watchdog:     enrollment.SwitchletArtifact{URL: f.watchdogURL, Digest: f.watchdogDigest},
		Supervisor:   enrollment.SwitchletArtifact{URL: f.supervisorURL, Digest: f.supervisorDigest},
		WriteCeiling: f.switchletCeiling,
		Commands:     f.switchletCommands,
	}
	if err := install.Validate(); err != nil {
		return nil, err
	}
	return install, nil
}
