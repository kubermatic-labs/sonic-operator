// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/releaseinfo"

	// Import all Kubernetes client auth plugins (e.g. Azure, GCP, OIDC, etc.)
	// to ensure that exec-entrypoint and run can make use of them.
	_ "k8s.io/client-go/plugin/pkg/client/auth"

	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/metrics/filters"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	networkingv1alpha1 "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/controller"
	"github.com/kubermatic-labs/sonic-operator/internal/enrollment"
	"github.com/kubermatic-labs/sonic-operator/internal/onie"
	"github.com/kubermatic-labs/sonic-operator/internal/version"
	"github.com/kubermatic-labs/sonic-operator/internal/ztp"
	// +kubebuilder:scaffold:imports
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))

	utilruntime.Must(networkingv1alpha1.AddToScheme(scheme))
	// +kubebuilder:scaffold:scheme
}

// nolint:gocyclo
func main() {
	if releaseinfo.PrintRequested() || version.PrintRequested("sonic-operator-manager") {
		return
	}
	var metricsAddr string
	var metricsCertPath, metricsCertName, metricsCertKey string
	var webhookCertPath, webhookCertName, webhookCertKey string
	var enableLeaderElection bool
	var probeAddr string
	var secureMetrics bool
	var enableHTTP2 bool
	var observeOnly bool
	var enableSwitchConfigCompiler bool
	var switchConfigStagedRollout bool
	var enableIntentCompiler bool
	var intentVLANRange, intentVNIRange string
	var intentRouteTargetASN uint
	var intentReleaseGroup string
	var allowSwitchletUpgrades, allowWatchdogUpgrades bool
	var artifactConcurrency int
	var disableProvisionsingServer bool
	var httpServerAddr, onieImagesDir, onieConfigFile, ztpMode, bootstrapControlKubeconfigFile string
	var httpServerTLSCertFile, httpServerTLSKeyFile string
	var enrollmentOpts enrollmentFlags
	var tlsOpts []func(*tls.Config)
	flag.StringVar(&metricsAddr, "metrics-bind-address", "0", "The address the metrics endpoint binds to. "+
		"Use :8443 for HTTPS or :8080 for HTTP, or leave as 0 to disable the metrics service.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")
	flag.BoolVar(&secureMetrics, "metrics-secure", true,
		"If set, the metrics endpoint is served securely via HTTPS. Use --metrics-secure=false to use HTTP instead.")
	flag.StringVar(&webhookCertPath, "webhook-cert-path", "", "The directory that contains the webhook certificate.")
	flag.StringVar(&webhookCertName, "webhook-cert-name", "tls.crt", "The name of the webhook certificate file.")
	flag.StringVar(&webhookCertKey, "webhook-cert-key", "tls.key", "The name of the webhook key file.")
	flag.StringVar(&metricsCertPath, "metrics-cert-path", "",
		"The directory that contains the metrics server certificate.")
	flag.StringVar(&metricsCertName, "metrics-cert-name", "tls.crt", "The name of the metrics server certificate file.")
	flag.StringVar(&metricsCertKey, "metrics-cert-key", "tls.key", "The name of the metrics server key file.")
	flag.BoolVar(&enableHTTP2, "enable-http2", false,
		"If set, HTTP/2 will be enabled for the metrics and webhook servers")
	flag.BoolVar(&observeOnly, "observe-only", true,
		"Serve no ZTP and ONIE provisioning and release no SwitchArtifact. The SwitchConfigs are compiled all the same: whether a switchlet writes is decided by managementPolicy of each object, spec.paused of the Switch and the write ceiling of the switchlet.")
	flag.BoolVar(&enableSwitchConfigCompiler, "enable-switchconfig-compiler", false,
		"Compile the device resources of each Switch into its SwitchConfig and Secret in the sonic-switches namespace, which must exist (config/switchconfig creates it). Adds Compiled and Applied conditions to source objects and a Compiled condition to each Switch. Each switch fetches its SwitchConfig and applies it. Off, no configuration is delivered and the objects report no status.")
	flag.BoolVar(&switchConfigStagedRollout, "switchconfig-staged-rollout", false,
		"Release new SwitchConfig revisions of the switches of a Fabric with spec.rollout in batches (switches join a Fabric with the label sonic.k8c.io/fabric). The compiler holds a changed revision, and sends nothing to the switch, until the switch's batch is released; Switch status.pendingSwitchConfig shows the held revision. A batch completes when its switches report appliedGeneration == generation with Configured, Running and Persisted True. Requires enable-switchconfig-compiler=true.")
	flag.BoolVar(&enableIntentCompiler, "enable-intent-compiler", false,
		"Compile the intent kinds VPC, Subnet, VPCPeering and External into device objects (SwitchVRF, SwitchVLAN, SwitchVLANVNI, SwitchL3Interface, SwitchBGP, SwitchBGPPeer) in Manage policy, owned by the intent object. The intent compiler never changes a device object it did not create. Requires enable-switchconfig-compiler=true.")
	flag.StringVar(&intentVLANRange, "intent-vlan-range", "1000-2999", "VLAN IDs the intent compiler allocates to Subnets, as min-max.")
	flag.StringVar(&intentVNIRange, "intent-vni-range", "100000-199999", "VNIs the intent compiler allocates to Subnets, as min-max.")
	flag.UintVar(&intentRouteTargetASN, "intent-route-target-asn", 65000, "Two-octet ASN of the route targets (<asn>:<vni>) the intent compiler allocates to Subnets.")
	flag.StringVar(&intentReleaseGroup, "intent-release-group", controller.DefaultIntentReleaseGroup,
		"Group whose members the admission policy config/intent-products lets delete a released SwitchVLAN or a placeholder of the intent layer (which frees its VLAN ID and ports for other tenants). Must equal the policy's variable releaseGroup; the manager checks it and names the group in its messages.")
	flag.IntVar(&artifactConcurrency, "artifact-concurrency", 4, "Number of SwitchArtifacts (switches) reconciled in parallel.")
	flag.BoolVar(&allowSwitchletUpgrades, "allow-switchlet-upgrades", false,
		"Release the switchlet versions declared in SwitchArtifacts. Whoever may create SwitchArtifact objects then decides which program runs as root on the switches: the switch checks the declared SHA-256 digest, not a signature. Requires observe-only=false, managementPolicy=Manage, and switches installed by ZTP with --supervisor-artifact-url.")
	flag.BoolVar(&allowWatchdogUpgrades, "allow-watchdog-upgrades", false,
		"Also release SwitchArtifacts that declare a version of the rollback watchdog (spec.watchdog). The switch rehearses the new watchdog, keeps it only after three good passes, and otherwise puts the previous one back. Requires allow-switchlet-upgrades=true.")
	flag.StringVar(&httpServerAddr, "http-server-address", "0", "The address the HTTP server for ZTP and ONIE binds to, e.g. :8082. Leave as 0 to disable it.")
	flag.StringVar(&ztpMode, "ztp-mode", "generated", "ZTP source. Only generated is supported: the script is rendered from the matching Switch object.")
	flag.StringVar(&bootstrapControlKubeconfigFile, "bootstrap-control-kubeconfig-file", "", "Optional kubeconfig file injected into generated containers that set injectControlKubeconfig=true.")
	flag.StringVar(&onieImagesDir, "onie-images-dir", "/var/lib/sonic-operator/onie", "The directory which contains the ONIE and SONiC installer image files.")
	flag.StringVar(&onieConfigFile, "onie-config-file", "/etc/onie.json", "Config file containing machine-to-image mappings for ONIE provisioning.")
	flag.BoolVar(&disableProvisionsingServer, "disable-static-config", false, "If set, the HTTP server for ZTP and ONIE will not be started.")
	flag.StringVar(&httpServerTLSCertFile, "http-server-tls-cert-file", "", "Serve ZTP, ONIE and enrollment over HTTPS with this certificate, for switches whose ONIE supports HTTPS. Requires --http-server-tls-key-file.")
	flag.StringVar(&httpServerTLSKeyFile, "http-server-tls-key-file", "", "Private key for --http-server-tls-cert-file.")
	enrollmentOpts.bind(flag.CommandLine)
	opts := zap.Options{
		Development: true,
	}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))
	if (httpServerTLSCertFile == "") != (httpServerTLSKeyFile == "") {
		setupLog.Error(nil, "--http-server-tls-cert-file and --http-server-tls-key-file must be set together")
		os.Exit(1)
	}
	if !enableSwitchConfigCompiler {
		setupLog.Info("WARNING: --enable-switchconfig-compiler is not set: no SwitchConfig is written, so no switch gets its configuration, and the status of the objects is not updated")
	}
	if enableIntentCompiler && !enableSwitchConfigCompiler {
		setupLog.Error(nil, "--enable-intent-compiler requires --enable-switchconfig-compiler")
		os.Exit(1)
	}
	if switchConfigStagedRollout && !enableSwitchConfigCompiler {
		setupLog.Error(nil, "--switchconfig-staged-rollout requires --enable-switchconfig-compiler")
		os.Exit(1)
	}
	if observeOnly {
		disableProvisionsingServer = true
		setupLog.Info("observe-only mode disables the ZTP and ONIE provisioning server")
	}
	// Like --metrics-bind-address, "0" (the default) disables the server rather
	// than being handed to ListenAndServe, which would fail and exit the manager.
	if !disableProvisionsingServer && (httpServerAddr == "0" || httpServerAddr == "") {
		disableProvisionsingServer = true
		setupLog.Info("ZTP and ONIE provisioning server disabled; set --http-server-address to enable it")
	}
	if allowWatchdogUpgrades && !allowSwitchletUpgrades {
		setupLog.Error(errors.New("--allow-watchdog-upgrades needs --allow-switchlet-upgrades"), "invalid artifact configuration")
		os.Exit(1)
	}
	var otherFeatures []string
	for name, on := range map[string]bool{
		"--observe-only=false": !observeOnly, "--enable-switchconfig-compiler": enableSwitchConfigCompiler,
		"--allow-switchlet-upgrades":    allowSwitchletUpgrades,
		"--switchconfig-staged-rollout": switchConfigStagedRollout,
		"--enable-intent-compiler":      enableIntentCompiler,
	} {
		if on {
			otherFeatures = append(otherFeatures, name)
		}
	}
	if err := enrollmentOpts.validateApprover(httpServerAddr != "0" && httpServerAddr != "", otherFeatures); err != nil {
		setupLog.Error(err, "invalid CSR approver configuration")
		os.Exit(1)
	}
	// if the enable-http2 flag is false (the default), http/2 should be disabled
	// due to its vulnerabilities. More specifically, disabling http/2 will
	// prevent from being vulnerable to the HTTP/2 Stream Cancellation and
	// Rapid Reset CVEs. For more information see:
	// - https://github.com/advisories/GHSA-qppj-fm5r-hxr3
	// - https://github.com/advisories/GHSA-4374-p667-p6c8
	disableHTTP2 := func(c *tls.Config) {
		setupLog.Info("disabling http/2")
		c.NextProtos = []string{"http/1.1"}
	}

	if !enableHTTP2 {
		tlsOpts = append(tlsOpts, disableHTTP2)
	}

	// Initial webhook TLS options
	webhookTLSOpts := tlsOpts
	webhookServerOptions := webhook.Options{
		TLSOpts: webhookTLSOpts,
	}

	if len(webhookCertPath) > 0 {
		setupLog.Info("Initializing webhook certificate watcher using provided certificates",
			"webhook-cert-path", webhookCertPath, "webhook-cert-name", webhookCertName, "webhook-cert-key", webhookCertKey)

		webhookServerOptions.CertDir = webhookCertPath
		webhookServerOptions.CertName = webhookCertName
		webhookServerOptions.KeyName = webhookCertKey
	}

	webhookServer := webhook.NewServer(webhookServerOptions)

	// Metrics endpoint is enabled in 'config/default/kustomization.yaml'. The Metrics options configure the server.
	// More info:
	// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.22.1/pkg/metrics/server
	// - https://book.kubebuilder.io/reference/metrics.html
	metricsServerOptions := metricsserver.Options{
		BindAddress:   metricsAddr,
		SecureServing: secureMetrics,
		TLSOpts:       tlsOpts,
	}

	if secureMetrics {
		// FilterProvider is used to protect the metrics endpoint with authn/authz.
		// These configurations ensure that only authorized users and service accounts
		// can access the metrics endpoint. The RBAC are configured in 'config/rbac/kustomization.yaml'. More info:
		// https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.22.1/pkg/metrics/filters#WithAuthenticationAndAuthorization
		metricsServerOptions.FilterProvider = filters.WithAuthenticationAndAuthorization
	}

	// If the certificate is not specified, controller-runtime will automatically
	// generate self-signed certificates for the metrics server. While convenient for development and testing,
	// this setup is not recommended for production.
	//
	// TODO(user): If you enable certManager, uncomment the following lines:
	// - [METRICS-WITH-CERTS] at config/default/kustomization.yaml to generate and use certificates
	// managed by cert-manager for the metrics server.
	// - [PROMETHEUS-WITH-CERTS] at config/prometheus/kustomization.yaml for TLS certification.
	if len(metricsCertPath) > 0 {
		setupLog.Info("Initializing metrics certificate watcher using provided certificates",
			"metrics-cert-path", metricsCertPath, "metrics-cert-name", metricsCertName, "metrics-cert-key", metricsCertKey)

		metricsServerOptions.CertDir = metricsCertPath
		metricsServerOptions.CertName = metricsCertName
		metricsServerOptions.KeyName = metricsCertKey
	}

	if enrollmentOpts.csrApprover {
		// The approver runs alone, under its own identity.
		if err := runCSRApprover(ctrl.GetConfigOrDie(), metricsServerOptions, probeAddr, enableLeaderElection, &enrollmentOpts); err != nil {
			setupLog.Error(err, "CSR approver failed")
			os.Exit(1)
		}
		return
	}

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsServerOptions,
		WebhookServer:          webhookServer,
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         enableLeaderElection,
		LeaderElectionID:       "7ada019f.sonic.k8c.io",
		// LeaderElectionReleaseOnCancel defines if the leader should step down voluntarily
		// when the Manager ends. This requires the binary to immediately end when the
		// Manager is stopped, otherwise, this setting is unsafe. Setting this significantly
		// speeds up voluntary leader transitions as the new leader don't have to wait
		// LeaseDuration time first.
		//
		// In the default scaffold provided, the program ends immediately after
		// the manager stops, so would be fine to enable this option. However,
		// if you are doing or is intended to do any operation such as perform cleanups
		// after the manager stops then its usage might be unsafe.
		// LeaderElectionReleaseOnCancel: true,
	})
	if err != nil {
		setupLog.Error(err, "unable to start manager")
		os.Exit(1)
	}
	// The intent CRDs are optional while the intent compiler is off: a
	// manager updated without them must still start, so nothing watches
	// Subnets unless the API server serves them.
	missingIntentCRDs, err := controller.MissingIntentCRDs(mgr.GetRESTMapper())
	if err != nil {
		setupLog.Error(err, "unable to check whether the intent CRDs are installed")
		os.Exit(1)
	}
	subnetCRD := !slices.Contains(missingIntentCRDs, "Subnet")
	if err := checkIntentCRDs(enableIntentCompiler, missingIntentCRDs); err != nil {
		setupLog.Error(err, "the intent compiler cannot start")
		os.Exit(1)
	}
	if !subnetCRD {
		setupLog.Info("the Subnet CRD is not installed; Subnets are not watched")
	}

	if err := (&controller.SwitchReconciler{
		Client: mgr.GetClient(),
		Scheme: mgr.GetScheme(),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "Switch")
		os.Exit(1)
	}
	if err := (&controller.SwitchInterfaceReconciler{
		Client: mgr.GetClient(),
		Scheme: mgr.GetScheme(),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "SwitchInterface")
		os.Exit(1)
	}
	// The result of the last check of the intent layer's admission policy,
	// shared by the intent compiler, the orphan sweeper and the monitor.
	productPolicy := &controller.ProductPolicyState{}
	var intentLock sync.Locker
	var policyChanged func(context.Context)
	if enableSwitchConfigCompiler {
		if err := (&controller.SwitchConfigReconciler{Client: mgr.GetClient(), APIReader: mgr.GetAPIReader(), StagedRollout: switchConfigStagedRollout,
			WatchSubnets: subnetCRD}).SetupWithManager(mgr); err != nil {
			setupLog.Error(err, "unable to create controller", "controller", "SwitchConfig")
			os.Exit(1)
		}
		if switchConfigStagedRollout {
			if err := (&controller.FabricRolloutReconciler{Client: mgr.GetClient(), APIReader: mgr.GetAPIReader()}).SetupWithManager(mgr); err != nil {
				setupLog.Error(err, "unable to create controller", "controller", "FabricRollout")
				os.Exit(1)
			}
		}
		if enableIntentCompiler {
			intent := &controller.IntentCompiler{Client: mgr.GetClient(), APIReader: mgr.GetAPIReader()}
			var err error
			if intent.VLANMin, intent.VLANMax, err = parseUintRange(intentVLANRange); err != nil {
				setupLog.Error(err, "invalid --intent-vlan-range")
				os.Exit(1)
			}
			if intent.VNIMin, intent.VNIMax, err = parseUintRange(intentVNIRange); err != nil {
				setupLog.Error(err, "invalid --intent-vni-range")
				os.Exit(1)
			}
			if intentRouteTargetASN > 65535 {
				setupLog.Error(nil, "--intent-route-target-asn must be a two-octet ASN")
				os.Exit(1)
			}
			intent.RouteTargetASN = uint32(intentRouteTargetASN)
			intent.ReleaseGroup = intentReleaseGroup
			intent.ProductPolicy = productPolicy
			intentLock = intent.PortLock()
			if err := intent.SetupWithManager(mgr); err != nil {
				setupLog.Error(err, "unable to create controller", "controller", "Intent")
				os.Exit(1)
			}
			policyChanged = intent.NotifyPolicyChanged
		}
	}
	if len(missingIntentCRDs) == 0 {
		// The orphan sweeper and the policy monitor run whether or not the
		// intent compiler is enabled: products whose intent object is gone
		// must not stay with marks that only the manager may remove.
		monitor := newIntentPolicyMonitor(mgr, intentReleaseGroup, productPolicy, policyChanged)
		if err := mgr.Add(monitor); err != nil {
			setupLog.Error(err, "unable to add the intent policy monitor")
			os.Exit(1)
		}
		if err := controller.SetupIntentOrphanSweeper(mgr, productPolicy, intentReleaseGroup, intentLock); err != nil {
			setupLog.Error(err, "unable to create controller", "controller", "IntentOrphans")
			os.Exit(1)
		}
	}
	switch {
	case enableIntentCompiler:
	case !subnetCRD:
		// Without the Subnet CRD there is no Subnet to finalize, and a watch
		// on it would keep the manager from starting.
		setupLog.Info("the Subnet CRD is not installed; the controller that finalizes Subnets while the intent compiler is disabled is skipped")
	default:
		// A Subnet that the intent compiler finalized must still be
		// deletable after the intent compiler was disabled. This controller
		// only reconciles Subnets that are being deleted and carry the
		// intent finalizer, and finalizes them as the intent compiler does
		// (releases and holds their SwitchVLANs, deletes their other
		// products).
		if err := (&controller.IntentDisabledSubnetReconciler{Client: mgr.GetClient(), APIReader: mgr.GetAPIReader(), ReleaseGroup: intentReleaseGroup}).SetupWithManager(mgr); err != nil {
			setupLog.Error(err, "unable to create controller", "controller", "IntentDisabledSubnet")
			os.Exit(1)
		}
	}
	var enrollmentServer *enrollment.Server
	if enrollmentOpts.enabled {
		if err := (&controller.EnrollmentReconciler{
			Client: mgr.GetClient(), APIReader: mgr.GetAPIReader(),
			Namespace: enrollmentOpts.namespace, Window: enrollmentOpts.window,
			Recorder: mgr.GetEventRecorder("sonic-enrollment"),
		}).SetupWithManager(mgr); err != nil {
			setupLog.Error(err, "unable to create controller", "controller", "Enrollment")
			os.Exit(1)
		}
		// The provisioning server creates CertificateSigningRequests for
		// unauthenticated callers; its identity must not be able to
		// approve them.
		if err := checkCannotApprove(context.Background(), mgr.GetConfig()); err != nil {
			setupLog.Error(err, "refusing to run enrollment")
			os.Exit(1)
		}
		if !disableProvisionsingServer {
			// The server answers only requests it created itself, which
			// kube-apiserver marks with its user name.
			self, err := selfUsername(context.Background(), mgr.GetConfig())
			if err != nil {
				setupLog.Error(err, "determining the provisioning server's user name")
				os.Exit(1)
			}
			rateLimit, err := enrollmentOpts.rateLimit()
			if err == nil {
				err = enrollment.ValidateCertificateLifetime(enrollmentOpts.certLifetime)
			}
			if err != nil {
				setupLog.Error(err, "invalid enrollment configuration")
				os.Exit(1)
			}
			enrollmentServer = enrollment.NewServer(mgr.GetClient(), mgr.GetAPIReader(), enrollment.Options{
				Namespace:           enrollmentOpts.namespace,
				Recorder:            mgr.GetEventRecorder("sonic-provisioning-server"),
				Requester:           self,
				RateLimit:           rateLimit,
				CertificateLifetime: enrollmentOpts.certLifetime,
			})
		}
	}
	// +kubebuilder:scaffold:builder
	if err := (&controller.ArtifactReconciler{Client: mgr.GetClient(), APIReader: mgr.GetAPIReader(), ObserveOnly: observeOnly, AllowSwitchletUpgrades: allowSwitchletUpgrades, AllowWatchdogUpgrades: allowWatchdogUpgrades, MaxConcurrentReconciles: artifactConcurrency}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create artifact controller")
		os.Exit(1)
	}
	// The fleet rollout only writes SwitchArtifacts; it runs where the
	// manager acts on them, so that a rollout never waits for confirmations
	// that cannot come.
	if allowSwitchletUpgrades && !observeOnly {
		if err := (&controller.ArtifactRolloutReconciler{AllowSwitchletUpgrades: allowSwitchletUpgrades, AllowWatchdogUpgrades: allowWatchdogUpgrades, Client: mgr.GetClient(), APIReader: mgr.GetAPIReader(), Recorder: mgr.GetEventRecorder("sonic-artifact-rollout")}).SetupWithManager(mgr); err != nil {
			setupLog.Error(err, "unable to create artifact rollout controller")
			os.Exit(1)
		}
	}

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up ready check")
		os.Exit(1)
	}
	if !disableProvisionsingServer {
		setupLog.Info("starting HTTP server")
		var ztpEnrollment *ztp.EnrollmentOptions
		if enrollmentServer != nil {
			ztpEnrollment, err = enrollmentOpts.ztpOptions(enrollmentServer, mgr.GetConfig().CAData, mgr.GetConfig().CAFile)
			if err != nil {
				setupLog.Error(err, "invalid enrollment configuration")
				os.Exit(1)
			}
		}
		provServer, err := setupProvisioningServer(httpServerAddr, onieImagesDir, onieConfigFile, ztpMode, bootstrapControlKubeconfigFile, mgr.GetAPIReader(), ztpEnrollment, enrollmentServer)
		if err != nil {
			setupLog.Error(err, "unable to setup HTTP server")
			os.Exit(1)
		}

		go func() {
			serve := provServer.ListenAndServe
			if httpServerTLSCertFile != "" {
				serve = func() error { return provServer.ListenAndServeTLS(httpServerTLSCertFile, httpServerTLSKeyFile) }
			}
			if err := serve(); err != nil {
				setupLog.Error(err, "http server failed")
				os.Exit(1)
			}
		}()
	}
	setupLog.Info("starting manager", "version", version.Get().Version, "commit", version.Get().Commit)
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		setupLog.Error(err, "problem running manager")
		os.Exit(1)
	}
}

func setupProvisioningServer(addr string, onieImagesDir string, onieConfigPath string, ztpMode string, bootstrapControlKubeconfigFile string, reader client.Reader, ztpEnrollment *ztp.EnrollmentOptions, enrollmentServer *enrollment.Server) (*http.Server, error) {
	of, err := os.Open(onieConfigPath)
	if err != nil {
		return nil, fmt.Errorf("unable to open onie config file: %w", err)
	}
	defer func() {
		if err := of.Close(); err != nil {
			setupLog.Error(err, "unable to close ONIE config file", "path", onieConfigPath)
		}
	}()

	var onieConf onie.Config
	if err := json.NewDecoder(of).Decode(&onieConf); err != nil {
		return nil, err
	}

	mux := http.NewServeMux()

	switch ztpMode {
	case "generated":
		opts := ztp.GeneratedOptions{ControlKubeconfigFile: bootstrapControlKubeconfigFile, Enrollment: ztpEnrollment}
		if enrollmentServer != nil {
			// /ztp issues join tokens: it is limited like /enroll.
			opts.RateLimit = enrollmentServer.Limit
		}
		ztp.RegisterGenerated(mux, reader, opts)
	default:
		return nil, fmt.Errorf("unsupported --ztp-mode %q: the templates and configmap modes were removed; set --ztp-mode=generated or drop the flag, and declare the switch in its Switch object", ztpMode)
	}
	onie.Register(mux, onieImagesDir, onieConf)
	if enrollmentServer != nil {
		enrollmentServer.Register(mux)
	}

	srv := &http.Server{Addr: addr, Handler: mux}
	if enrollmentServer != nil {
		// With enrollment the server issues credentials to unauthenticated
		// clients, so a client that sends its headers or body slowly must
		// not hold a connection forever. There is no WriteTimeout: the
		// server also serves ONIE installer images, whose download may take
		// long. Without enrollment the server keeps its earlier settings.
		srv.ReadHeaderTimeout = 10 * time.Second
		srv.ReadTimeout = 30 * time.Second
		srv.IdleTimeout = 2 * time.Minute
	}
	return srv, nil
}

// parseUintRange parses min-max.
func parseUintRange(s string) (uint32, uint32, error) {
	lo, hi, ok := strings.Cut(s, "-")
	if !ok {
		return 0, 0, fmt.Errorf("%q is not a min-max range", s)
	}
	a, err := strconv.ParseUint(lo, 10, 32)
	if err != nil {
		return 0, 0, fmt.Errorf("%q is not a min-max range: %w", s, err)
	}
	b, err := strconv.ParseUint(hi, 10, 32)
	if err != nil {
		return 0, 0, fmt.Errorf("%q is not a min-max range: %w", s, err)
	}
	return uint32(a), uint32(b), nil
}

// checkIntentCRDs refuses to start the intent compiler without all four
// intent CRDs: its watches on them would keep the manager from starting, with
// an error that does not name the cause.
func checkIntentCRDs(enabled bool, missing []string) error {
	if enabled && len(missing) > 0 {
		return fmt.Errorf("--enable-intent-compiler is set, but the API server does not serve the intent kinds %s (sonic.k8c.io/v1alpha1): install the intent CRDs (VPC, Subnet, VPCPeering, External) or unset the flag",
			strings.Join(missing, ", "))
	}
	return nil
}

// newIntentPolicyMonitor checks the admission policy that reserves the
// intent compiler's device objects for the manager (config/intent-products)
// once now, records the result in state and returns the monitor that checks
// it again every minute. The manager starts without the policy, but logs a
// warning, and every intent object reports ProductPolicy=False: without it,
// whoever may write device objects may change which ports are in a tenant's
// Subnet. It also lists the device objects with reserved names that the
// policy makes read-only.
func newIntentPolicyMonitor(mgr ctrl.Manager, group string, state *controller.ProductPolicyState, changed func(context.Context)) *controller.IntentPolicyMonitor {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	user, err := controller.ManagerUserName(ctx, mgr.GetClient())
	if err != nil {
		setupLog.Error(err, "WARNING: the manager's user name could not be determined; the admission policy of the intent layer is reported as not in force")
	}
	monitor := &controller.IntentPolicyMonitor{Reader: mgr.GetAPIReader(), User: user, ReleaseGroup: group, State: state, OnChange: changed}
	ctx = logf.IntoContext(ctx, setupLog)
	monitor.Check(ctx)
	if reserved, err := controller.ReservedNameObjects(ctx, mgr.GetAPIReader()); err != nil {
		setupLog.Error(err, "unable to list device objects with names reserved for the intent layer")
	} else if len(reserved) > 0 {
		setupLog.Info("WARNING: these device objects have names reserved for the intent layer (vpc-, subnet-, external-) but are not its products; "+
			"with the admission policy config/intent-products they are read-only to everybody but the manager, and only the release group may delete them: "+
			"recreate them under other names (see docs/usage/intent.md, Upgrading)", "objects", reserved)
	}
	return monitor
}
