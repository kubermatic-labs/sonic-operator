// SPDX-License-Identifier: Apache-2.0

package main

import (
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/kubermatic-labs/sonic-operator/internal/enrollment"
	"github.com/kubermatic-labs/sonic-operator/internal/ztp"
)

// enrollmentFlags configures switch enrollment (--enable-enrollment).
type enrollmentFlags struct {
	enabled          bool
	namespace        string
	window           time.Duration
	apiServer        string
	apiServerCAFile  string
	serverURL        string
	switchletURL     string
	switchletDigest  string
	switchletKeyFile string
	readFile         func(string) ([]byte, error)

	csrApprover         bool
	enrollmentRequester string
}

func (f *enrollmentFlags) bind(fs *flag.FlagSet) {
	fs.BoolVar(&f.enabled, "enable-enrollment", false,
		"Enroll switches with single-use join tokens. A Switch with spec.provisioningGeneration > 0 gets a provisioning window; "+
			"generated ZTP scripts carry a join token, and the provisioning server redeems it at /enroll for a CertificateSigningRequest, "+
			"which it can create but never approve. Requires --ztp-mode=generated and the namespace from config/enrollment.")
	fs.StringVar(&f.namespace, "enrollment-namespace", enrollment.DefaultNamespace, "Namespace of the hashed join token Secrets.")
	fs.DurationVar(&f.window, "provisioning-window", enrollment.DefaultWindow, "How long a provisioning window stays open after spec.provisioningGeneration or spec.enrollment.reopenWindow changes.")
	fs.StringVar(&f.apiServer, "enrollment-apiserver-url", "", "kube-apiserver https URL as switches reach it, written into the enrollment bootstrap. Required with --enable-enrollment.")
	fs.StringVar(&f.apiServerCAFile, "enrollment-apiserver-ca-file", "", "PEM CA bundle that verifies --enrollment-apiserver-url. Defaults to the CA of the manager's own kube-apiserver connection.")
	fs.StringVar(&f.serverURL, "enrollment-server-url", "", "Base URL of the provisioning server as switches reach it. Defaults to the scheme and host of each ZTP request.")
	fs.StringVar(&f.switchletURL, "switchlet-artifact-url", "", "Download URL of the switchlet artifact, written into the enrollment bootstrap.")
	fs.StringVar(&f.switchletDigest, "switchlet-artifact-digest", "", "Digest (sha256:<hex>) of the switchlet artifact, written into the enrollment bootstrap.")
	fs.StringVar(&f.switchletKeyFile, "switchlet-artifact-signing-key-file", "", "PEM public key that verifies the switchlet artifact signature, written into the enrollment bootstrap.")
	fs.BoolVar(&f.csrApprover, "enable-csr-approver", false,
		"Approve switch client certificates and write per-switch RBAC in the sonic-switches namespace. Enrollment requests are approved only inside an open "+
			"provisioning window (or by an operator with spec.enrollment.approval: Manual), renewals only for the requester's own identity while its RoleBinding exists. "+
			"Bumping spec.provisioningGeneration or deleting the Switch removes the RoleBinding. Requires --enable-enrollment and the RBAC from config/switch-access.")
	fs.StringVar(&f.enrollmentRequester, "csr-approver-enrollment-requester", "",
		"User name of the provisioning server, the only creator of enrollment requests the approver accepts. Defaults to the manager's own user name, "+
			"which is right when the provisioning server runs in the manager.")
}

// validateApprover checks the CSR approver flags.
func (f *enrollmentFlags) validateApprover() error {
	if f.csrApprover && !f.enabled {
		return fmt.Errorf("--enable-csr-approver requires --enable-enrollment")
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
	return opts, nil
}
