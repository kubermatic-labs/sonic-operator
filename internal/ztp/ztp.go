// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package ztp

import (
	"context"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"path"
	"strings"

	"sigs.k8s.io/controller-runtime/pkg/client"

	networkingv1alpha1 "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/enrollment"
)

//go:embed templates
var templateFS embed.FS

type generatedHandler struct {
	reader                    client.Reader
	controlKubeconfigFilePath string
	enrollment                *EnrollmentOptions
}

// GeneratedOptions configures declarative, Switch-backed ZTP rendering.
type GeneratedOptions struct {
	// ControlKubeconfigFile is an optional kubeconfig mounted into the operator
	// pod. It is injected only into generated containers that
	// explicitly opt in.
	ControlKubeconfigFile string

	// Enrollment, when set, adds the enrollment bootstrap to the script of
	// every Switch with a positive spec.provisioningGeneration.
	Enrollment *EnrollmentOptions

	// RateLimit, when set, wraps the /ztp handler. With enrollment /ztp
	// issues join tokens to unauthenticated clients and is limited like the
	// enrollment endpoints.
	RateLimit func(http.Handler) http.Handler
}

// TokenIssuer issues a join token for a switch whose provisioning window is open.
type TokenIssuer interface {
	IssueToken(ctx context.Context, sw *networkingv1alpha1.Switch) (string, error)
}

// EnrollmentOptions configures the enrollment bootstrap in generated scripts.
type EnrollmentOptions struct {
	Issuer TokenIssuer
	// APIServer is the kube-apiserver URL switches connect to.
	APIServer string
	// APIServerCABundle is the PEM CA bundle that verifies APIServer.
	APIServerCABundle []byte
	// ServerURL is the provisioning server's base URL as switches reach it.
	// When empty it is derived from the ZTP request.
	ServerURL string
	// ServerCABundle is the PEM CA bundle that verifies ServerURL, which
	// must then be https. The switchlet enrolls with it in place of its
	// system trust store, and the script's downloads trust it in addition.
	// Empty means the switch's system trust store for both.
	ServerCABundle []byte
	// Switchlet optionally identifies the switchlet artifact.
	Switchlet *enrollment.SwitchletArtifact
	// Install, when set, makes the script install the switchlet and its
	// rollback watchdog on every enrolling Switch delivered by its switchlet.
	Install *SwitchletInstall
}

// RegisterGenerated renders a complete ZTP script from the matching Switch
// object.
func RegisterGenerated(mux *http.ServeMux, reader client.Reader, options GeneratedOptions) {
	var h http.Handler = &generatedHandler{
		reader:                    reader,
		controlKubeconfigFilePath: options.ControlKubeconfigFile,
		enrollment:                options.Enrollment,
	}
	if options.RateLimit != nil {
		h = options.RateLimit(h)
	}
	mux.Handle("GET /ztp", h)
}

func (h *generatedHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	matched, err := matchingSwitch(r, h.reader)
	if err != nil {
		handleErr(w, err)
		return
	}

	data, err := buildGeneratedModeTemplateData(matched, h.controlKubeconfigFilePath)
	if err != nil {
		handleErr(w, fmt.Errorf("rendering generated ZTP for switch %q: %w", matched.Name, err))
		return
	}
	if h.enrollment != nil {
		data.Install, data.InstallSkipped, err = switchletInstallData(matched, h.enrollment.Install)
		if err != nil {
			handleErr(w, fmt.Errorf("switchlet installation for switch %q: %w", matched.Name, err))
			return
		}
		if data.Install != nil && len(h.enrollment.ServerCABundle) != 0 {
			data.Install.DownloadCA = base64.StdEncoding.EncodeToString(h.enrollment.ServerCABundle)
		}
		if data.Install != nil && data.SaveLock == "" {
			data.SaveLock = switchletSaveLock
		}
	}
	// The token is issued last, once everything else rendered, so that a
	// broken Switch spec does not burn tokens.
	if h.enrollment != nil && matched.Spec.ProvisioningGeneration > 0 {
		data.Enrollment, err = h.enrollmentData(r, matched)
		var refusal *enrollment.Error
		switch {
		case err == nil:
		case errors.As(err, &refusal) && refusal.WindowSpent() && !enrollment.InjectsControlKubeconfig(matched):
			// The window issues no further token until a spec change opens
			// a new one, so the rest of the script is served instead of
			// being withheld. Conflicts (a fetch after redemption) were
			// already reported by the issuer.
			data.EnrollmentSkipped = refusal.Msg
			w.Header().Set(EnrollmentHeader, refusal.Reason)
			slog.Info("serving generated ZTP without enrollment bootstrap", "switch", matched.Name, "reason", refusal.Reason)
		default:
			handleErr(w, fmt.Errorf("enrollment bootstrap for switch %q: %w", matched.Name, err))
			return
		}
	}
	script, err := executeGeneratedScript(data)
	if err != nil {
		handleErr(w, fmt.Errorf("rendering generated ZTP for switch %q: %w", matched.Name, err))
		return
	}

	w.Header().Set("Content-Type", "text/x-shellscript; charset=utf-8")
	if _, err := fmt.Fprint(w, script); err != nil {
		slog.Error("failed to write generated ZTP script", "switch", matched.Name, "err", err)
	}
}

// EnrollmentHeader carries the reason when a generated script that would
// enroll the switch is served without the enrollment bootstrap.
const EnrollmentHeader = "X-Sonic-Enrollment"

func matchingSwitch(r *http.Request, reader client.Reader) (*networkingv1alpha1.Switch, error) {
	ap, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return nil, err
	}

	switches := &networkingv1alpha1.SwitchList{}
	if err := reader.List(r.Context(), switches); err != nil {
		return nil, fmt.Errorf("listing switches for ZTP: %w", err)
	}

	var matched *networkingv1alpha1.Switch
	for i := range switches.Items {
		switchConfig := switches.Items[i].Spec.ZTP
		if switchConfig == nil {
			continue
		}
		configuredAddr, err := netip.ParseAddr(switchConfig.SourceAddress)
		if err != nil {
			// One misconfigured Switch must not block provisioning of all others.
			slog.Warn("ignoring switch with invalid ZTP source address", "switch", switches.Items[i].Name, "sourceAddress", switchConfig.SourceAddress, "err", err)
			continue
		}
		// Compare unmapped so an IPv4-mapped IPv6 peer matches its IPv4 form.
		if configuredAddr.Unmap() != ap.Addr().Unmap() {
			continue
		}
		if matched != nil {
			return nil, fmt.Errorf("multiple switches use ZTP source address %q", ap.Addr())
		}
		matched = &switches.Items[i]
	}
	if matched == nil {
		return nil, fmt.Errorf("no switch configured for ZTP source address %q", ap.Addr())
	}
	return matched, nil
}

func (h *generatedHandler) enrollmentData(r *http.Request, sw *networkingv1alpha1.Switch) (*generatedModeEnrollmentData, error) {
	base := strings.TrimSuffix(h.enrollment.ServerURL, "/")
	if base == "" {
		scheme := "http"
		if r.TLS != nil {
			scheme = "https"
		}
		base = scheme + "://" + r.Host
	}
	token, err := h.enrollment.Issuer.IssueToken(r.Context(), sw)
	if err != nil {
		return nil, err
	}
	bootstrap := enrollment.Bootstrap{
		Switch:                           sw.Name,
		ObjectName:                       enrollment.BootstrapObjectName(sw.Name, sw.ObjectName()),
		ProvisioningGeneration:           sw.Spec.ProvisioningGeneration,
		Username:                         networkingv1alpha1.SwitchIdentityUsername(sw.Name, sw.UID, sw.Spec.ProvisioningGeneration),
		Group:                            networkingv1alpha1.SwitchIdentityGroup,
		JoinToken:                        token,
		EnrollURL:                        base + enrollment.EnrollPath,
		CertificateURL:                   base + enrollment.CertificatePath,
		RenewalCertificateSigningRequest: enrollment.RenewalCSRName(sw.Name),
		APIServer:                        h.enrollment.APIServer,
		APIServerCABundle:                string(h.enrollment.APIServerCABundle),
		EnrollCABundle:                   string(h.enrollment.ServerCABundle),
		Switchlet:                        h.enrollment.Switchlet,
	}
	encoded, err := json.Marshal(bootstrap)
	if err != nil {
		return nil, err
	}
	return &generatedModeEnrollmentData{
		Path:             enrollment.BootstrapPath,
		Dir:              path.Dir(enrollment.BootstrapPath),
		EncodedBootstrap: base64.StdEncoding.EncodeToString(encoded),
	}, nil
}

func handleErr(w http.ResponseWriter, e error) {
	var withStatus interface{ HTTPStatus() int }
	if errors.As(e, &withStatus) {
		w.WriteHeader(withStatus.HTTPStatus())
		if _, err := fmt.Fprint(w, e.Error()); err != nil {
			slog.Error("failed to write back previous error", "e", e, "err", err)
		}
		return
	}
	w.WriteHeader(http.StatusInternalServerError)
	_, err := fmt.Fprint(w, e.Error())
	if err != nil {
		slog.Error("failed to write back previous error", "e", e, "err", err)
	}
}
