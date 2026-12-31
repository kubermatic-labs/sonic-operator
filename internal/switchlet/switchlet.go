// SPDX-License-Identifier: Apache-2.0

// Package switchlet is the Kubernetes API client of the switchlet: like a kubelet
// on a node, it holds the switch's own client certificate, watches the
// switch's SwitchConfig with a metadata.name field selector, hands each new
// generation to the switchlet's transaction engine, confirms it by writing
// status.attemptedGeneration over a new connection, reports status only
// when it changes, renews its Lease as heartbeat, and runs the one pending
// request of the switch's SwitchCommand (see Commander).
//
// It never reverts a confirmed configuration because kube-apiserver is
// unreachable: the transaction engine keeps the last applied generation,
// and the switchlet retries with backoff. A deleted SwitchConfig is not an
// instruction to remove configuration.
package switchlet

import (
	"cmp"
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/devicefacts"
	"github.com/kubermatic-labs/sonic-operator/internal/enrollment"
	swerrors "github.com/kubermatic-labs/sonic-operator/internal/switchlet/errors"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn"
	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
)

// Applier is the switchlet side: the write gates, the transaction engine, the
// ownership record and the latch.
type Applier interface {
	// ApplySwitchConfig applies one generation through the transaction
	// engine and returns the generation status code (switchlet errors; 0 is
	// applied, confirmed and persisted) and message.
	ApplySwitchConfig(ctx context.Context, d *swtypes.SwitchConfigDelivery) (ApplyResult, error)
	// EngineStatus returns the transaction journal's state: the last
	// applied generation and the latched failure.
	EngineStatus(ctx context.Context) (txn.Status, error)
	// Claims returns the claims of the network journal and of the
	// ownership record.
	Claims(ctx context.Context) ([]string, error)
	// OwnershipUnknown reports whether the switchlet keeps an ownership record
	// (--switchconfig-ownership-file) and has lost it: it then deletes
	// nothing until an operator confirms the claims of a generation.
	OwnershipUnknown(ctx context.Context) (bool, error)
	// RoutingMode returns the routing configuration framework the switch is
	// configured for: Unified or Traditional, or "" when CONFIG_DB names
	// neither consistently.
	RoutingMode(ctx context.Context) (string, error)
}

// ApplyResult is the switchlet's answer to one generation.
type ApplyResult struct {
	Code    uint32
	Message string
	// Ownership is swtypes.OwnershipKnown, swtypes.OwnershipUnknown or empty.
	Ownership     string
	Deleted       []string
	DeleteBlocked []string
	Results       []swtypes.SwitchConfigEntryResult
}

// Condition reasons the switchlet reports on SwitchConfig.
const (
	ReasonApplied                 = "Applied"
	ReasonRolledBack              = api.SwitchConfigReasonRolledBack
	ReasonUnsupportedSchema       = api.SwitchConfigReasonUnsupportedSchema
	ReasonOwnershipUnknown        = api.SwitchConfigReasonOwnershipUnknown
	ReasonDeleteBlocked           = api.SwitchConfigReasonDeleteBlocked
	ReasonNotSupportedBySwitchlet = "NotSupportedBySwitchlet"
	ReasonInvalidSpec             = "InvalidSpec"
	ReasonSecretMissing           = "SecretMissing"
	ReasonSwitchPaused            = api.SwitchConfigReasonPaused
	ReasonForeignJournalRecords   = "ForeignJournalRecords"
	ReasonRoutingModeMismatch     = "RoutingModeMismatch"
	ReasonNotApplied              = "NotApplied"
	ReasonOperationPending        = "NetworkOperationPending"
	ReasonInconclusive            = "Inconclusive"
)

// Driver describes the switch's driver in status.driver.
var Driver = api.SwitchConfigDriverStatus{
	Name: "sonic-community",
	// The sections of a SwitchConfig this switchlet applies, and
	// commit-confirm of every generation, and that it enforces a pause.
	Capabilities: []string{"bgp", "bgp-peer", api.SwitchConfigCapabilityBGPPeerBFD, "commit-confirm", "l3-interface", "management", api.SwitchConfigCapabilityMLAG, api.SwitchConfigCapabilityPause, "port", "port-channel", "static-route", "system", api.SwitchConfigCapabilitySystemServices, "vrf"},
}

// Config configures a switchlet.
type Config struct {
	// Endpoint is kube-apiserver.
	Endpoint Endpoint
	// Credentials hold the client certificate.
	Credentials *Credentials
	// Name is the switch's name. Its SwitchArtifact has it.
	Name string
	// ObjectName is the name of its SwitchConfig, Secret, Lease and
	// SwitchCommand (enrollment.Bootstrap.ObjectName). Default Name.
	ObjectName string
	// Namespace holds them. Default sonic-switches.
	Namespace string
	// Username is the switch identity, switch:<name>:<tag>:<generation>,
	// until a certificate is installed: from then on the identity is the
	// one the current certificate carries, so that a re-enrollment under a
	// new provisioning generation renews the Lease and requests renewals
	// as the new identity.
	Username string
	// Applier applies generations.
	Applier Applier
	// Facts reads the device facts reported in status.device and
	// status.interfaces; nil reports none.
	Facts FactsReader
	// FactsInterval is how often they are read, and the least time between
	// two writes of them. Default DefaultFactsInterval.
	FactsInterval time.Duration
	// DriverVersion is reported in status.driver.version.
	DriverVersion string
	// LeaseDuration and RenewInterval set the heartbeat. Default 40s and 10s.
	LeaseDuration time.Duration
	RenewInterval time.Duration
	// MinBackoff and MaxBackoff bound the retry of a generation that could
	// not be applied, or of a status that could not be written. Default 2s
	// and 5m.
	MinBackoff time.Duration
	MaxBackoff time.Duration
	// RequestTimeout bounds every request except the watch. Default 30s.
	RequestTimeout time.Duration
	// Renewal renews the client certificate; nil disables rotation.
	Renewal *RenewalConfig
	// Commander runs the requests of the switch's SwitchCommand; nil does
	// not watch SwitchCommand at all.
	Commander Commander
	// Upgrader replaces this switchlet as the switch's SwitchArtifact
	// declares; nil does not watch SwitchArtifact at all.
	Upgrader Upgrader
	// UpgradePoll is how often a running upgrade is looked at. Default 5s.
	UpgradePoll time.Duration
	// Releaser reports the claims that a generation dropped and the switch
	// kept, and releases them (ReleaseClaims). nil reports only those of the
	// last applied generation, and refuses ReleaseClaims.
	Releaser ClaimReleaser
	// Claimer records adopted VLANs as owned (ClaimVLANs). nil refuses
	// ClaimVLANs; the capability also needs Commander, VLANs and
	// VLANDeletion.
	Claimer VLANClaimer
	// VLANs keeps the owners of VLAN records and reads the members back for
	// status.vlans. nil reports neither them nor the capability.
	VLANs VLANBackend
	// VLANDeletion: the switchlet keeps the ownership record that deletionPolicy
	// Delete of a VLAN needs.
	VLANDeletion bool
	// Breakouts: the local write ceiling permits port breakouts
	// (spec.breakouts), and the switchlet reports the capability.
	Breakouts bool
	// MLAGChecker checks spec.mlag on the switch; nil reports every requested
	// check as failed.
	MLAGChecker MLAGChecker
	// MLAGCheckInterval is how often a requested check runs again, and
	// MLAGRefreshInterval how often an unchanged eligible result is written
	// again with a new checkedAt. Default 30s and 2m.
	MLAGCheckInterval   time.Duration
	MLAGRefreshInterval time.Duration
	// MaxCommandOutput bounds the output kept of one command. Default 64 KiB,
	// at most 256 KiB.
	MaxCommandOutput int
	// CommandRecordDir is the private (0700) directory of the switch's
	// durable record of the destructive SwitchCommand requests it started
	// (see executedRecord). Without it, no Reboot runs.
	CommandRecordDir string
	// Elapsed returns the time since the switchlet started, on a clock that
	// does not step with the wall clock: a Reboot issued before the
	// switchlet started is refused (see executedRecord). Default: the
	// monotonic time since New.
	Elapsed func() time.Duration
	// RebootApplyHold is how long the switchlet applies no generation after
	// the switch accepted a Reboot, while it shuts down. Default 10m; the
	// process normally ends before.
	RebootApplyHold time.Duration
	Logf            func(format string, args ...any)
	Now             func() time.Time
}

// RenewalConfig configures certificate rotation.
type RenewalConfig struct {
	// Retry is the wait after a failed renewal attempt. Default 1m.
	Retry time.Duration
	// BlockedRetry is the wait after the renewal request could not be read
	// back. Default 1h.
	BlockedRetry time.Duration
	// Reenroll re-enrolls once the certificate expired. It blocks until a
	// new certificate is installed or ctx ends.
	Reenroll func(ctx context.Context) error
	// Identity returns the switch name and identity that the enrollment
	// bootstrap names now. nil disables the check.
	Identity func() (switchName, username string, err error)
	// IdentityInterval is how often Identity is checked. Default 1m.
	IdentityInterval time.Duration
	// ReenrollTimeout bounds one re-enrollment as a new identity that the
	// bootstrap names while the current certificate is still valid. Default
	// 2m.
	ReenrollTimeout time.Duration
}

// Switchlet runs the watch, the apply loop, the heartbeat and rotation.
type Switchlet struct {
	cfg     Config
	clients *kubeClients

	informer cache.SharedIndexInformer
	wake     chan struct{}
	// commands serves SwitchCommand; nil without a Commander.
	commands *commandRunner
	// upgrades serves SwitchArtifact; nil without an Upgrader.
	upgrades *upgradeRunner
	// applying is held while a generation is applied, through its
	// commit-confirm window, and while a Reboot runs and the switch shuts
	// down after it (Config.RebootApplyHold): the two never overlap.
	applying sync.Mutex
	// stop ends Run; Run sets it.
	stop context.CancelCauseFunc
	// facts reports the device facts; it never holds up a generation.
	facts factsReporter
	// identityWake asks rotation to read the bootstrap's identity now.
	identityWake chan struct{}
	// identityProblem is the last bootstrap identity problem logged, so
	// that it is logged once.
	identityProblem string
	// identityRetryAt is when rotation tries again to re-enroll as the
	// bootstrap's identity after an attempt failed; rotation only uses it.
	identityRetryAt time.Time

	// blocked are the deletes the switch refused with the generation it
	// applied last in this process; only Sync uses it.
	blocked blockedDeletes
	// mlag is the check of spec.mlag; only Run's loop uses it.
	mlag mlagCheckState

	mu sync.Mutex
	// uid is the UID of the SwitchConfig a generation is applied for.
	uid types.UID
	// rebootHeldUntil is set while applying is held after the switch
	// accepted a Reboot.
	rebootHeldUntil time.Time
	// renewalProblem is the last rotation problem, for logs and tests.
	renewalProblem error
	// refusedReconnect is when a refused request last dropped the
	// connections.
	refusedReconnect time.Time
	// identityRefusedAt is when kube-apiserver last showed that it does not
	// accept the switch's credential (identityRefusal); zero once it
	// accepted it again. It counts only for identityRefusalEvidence.
	identityRefusedAt time.Time
	// inconclusive is a report of a rolled-back attempt that status does not
	// show yet.
	inconclusive *inconclusiveAttempt
}

// New validates cfg and builds the switchlet. It does not contact the API.
func New(cfg Config) (*Switchlet, error) {
	if cfg.Credentials == nil || cfg.Applier == nil || cfg.Name == "" || cfg.Username == "" || cfg.Endpoint.Server == "" {
		return nil, errors.New("switchlet: credentials, applier, switch name, identity and API server are required")
	}
	cfg.ObjectName = cmp.Or(cfg.ObjectName, cfg.Name)
	if cfg.Namespace == "" {
		cfg.Namespace = api.SwitchConfigNamespace
	}
	if cfg.LeaseDuration <= 0 {
		cfg.LeaseDuration = 40 * time.Second
	}
	if cfg.RenewInterval <= 0 {
		cfg.RenewInterval = 10 * time.Second
	}
	if cfg.MinBackoff <= 0 {
		cfg.MinBackoff = 2 * time.Second
	}
	if cfg.MaxBackoff < cfg.MinBackoff {
		cfg.MaxBackoff = max(5*time.Minute, cfg.MinBackoff)
	}
	if cfg.RequestTimeout <= 0 {
		cfg.RequestTimeout = 30 * time.Second
	}
	if cfg.MLAGCheckInterval <= 0 {
		cfg.MLAGCheckInterval = 30 * time.Second
	}
	if cfg.MLAGRefreshInterval <= 0 {
		cfg.MLAGRefreshInterval = 2 * time.Minute
	}
	if cfg.Logf == nil {
		cfg.Logf = log.Printf
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.FactsInterval <= 0 {
		cfg.FactsInterval = DefaultFactsInterval
	}
	if cfg.UpgradePoll <= 0 {
		cfg.UpgradePoll = defaultUpgradePoll
	}
	if cfg.RebootApplyHold <= 0 {
		cfg.RebootApplyHold = DefaultRebootApplyHold
	}
	if cfg.Elapsed == nil {
		start := time.Now()
		cfg.Elapsed = func() time.Duration { return time.Since(start) }
	}
	clients, err := newKubeClients(cfg.Endpoint, cfg.Credentials, 0)
	if err != nil {
		return nil, err
	}
	s := &Switchlet{cfg: cfg, clients: clients, wake: make(chan struct{}, 1), identityWake: make(chan struct{}, 1), facts: factsReporter{wake: make(chan struct{}, 1)}}
	lw := cache.NewListWatchFromClient(clients.switchConfigs, "switchconfigs", cfg.Namespace, fields.OneTermEqualSelector("metadata.name", cfg.ObjectName))
	s.informer = cache.NewSharedIndexInformer(lw, &api.SwitchConfig{}, 10*time.Minute, cache.Indexers{})
	// A watch or list refused with 401 while the store holds a valid
	// certificate ran over a connection that still presents an old one.
	if err := s.informer.SetWatchErrorHandlerWithContext(func(ctx context.Context, r *cache.Reflector, err error) {
		cache.DefaultWatchErrorHandler(ctx, r, err)
		s.refused(err)
	}); err != nil {
		return nil, err
	}
	notify := func(any) { s.poke() }
	if _, err := s.informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj any) {
			notify(obj)
			s.facts.poke()
		},
		UpdateFunc: func(old, obj any) {
			// The switchlet's own report of device facts is nothing to
			// apply, and must not cut the backoff of a generation short.
			before, ok1 := old.(*api.SwitchConfig)
			after, ok2 := obj.(*api.SwitchConfig)
			if ok1 && ok2 && devicefacts.OnlyChange(before, after) {
				return
			}
			notify(obj)
		},
		// A deleted SwitchConfig is not an instruction to remove
		// configuration: the switch keeps its last applied generation.
		DeleteFunc: func(any) {
			cfg.Logf("SwitchConfig %s/%s was deleted; keeping the last applied configuration", cfg.Namespace, cfg.ObjectName)
		},
	}); err != nil {
		return nil, err
	}
	if cfg.Commander != nil {
		if err := s.newCommandRunner(); err != nil {
			return nil, err
		}
	}
	if cfg.Upgrader != nil {
		if err := s.newUpgradeRunner(); err != nil {
			return nil, err
		}
	}
	return s, nil
}

func (s *Switchlet) poke() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// ErrObjectsRenamed is what Run returns after the switchlet enrolled as an
// identity whose objects have another name than Config.ObjectName: everything
// that watches and writes them has to start again for the new name.
var ErrObjectsRenamed = errors.New("the switch enrolled as an identity whose SwitchConfig, Secret, Lease and SwitchCommand have another name")

// Run runs until ctx ends, or returns ErrObjectsRenamed.
func (s *Switchlet) Run(ctx context.Context) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	s.stop = cancel
	s.run(ctx)
	if err := context.Cause(ctx); errors.Is(err, ErrObjectsRenamed) {
		return err
	}
	return nil
}

func (s *Switchlet) run(ctx context.Context) {
	defer s.clients.close()
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); s.informer.Run(ctx.Done()) }()
	go func() { defer wg.Done(); s.heartbeat(ctx) }()
	if s.cfg.Renewal != nil {
		wg.Add(1)
		go func() { defer wg.Done(); s.rotate(ctx) }()
	}
	if s.cfg.Facts != nil {
		wg.Add(1)
		go func() { defer wg.Done(); s.reportFacts(ctx) }()
	}
	if s.commands != nil {
		wg.Add(1)
		go func() { defer wg.Done(); s.runCommands(ctx) }()
	}
	if s.upgrades != nil {
		wg.Add(1)
		go func() { defer wg.Done(); s.runUpgrades(ctx) }()
	}
	backoff := s.cfg.MinBackoff
	timer := time.NewTimer(time.Hour)
	timer.Stop()
	// The check of spec.mlag has its own timer: it neither waits for the
	// retry of a generation nor causes one.
	mlagTimer := time.NewTimer(time.Hour)
	mlagTimer.Stop()
	for {
		select {
		case <-ctx.Done():
			timer.Stop()
			mlagTimer.Stop()
			wg.Wait()
			return
		case <-s.wake:
		case <-timer.C:
		case <-mlagTimer.C:
			resetTimer(mlagTimer, s.syncMLAG(ctx))
			continue
		}
		if !s.informer.HasSynced() {
			timer.Reset(time.Second)
			continue
		}
		retry := s.Sync(ctx)
		timer.Stop()
		switch {
		case retry == 0:
			backoff = s.cfg.MinBackoff
		case retry > 0:
			timer.Reset(retry)
		default:
			timer.Reset(backoff)
			backoff = min(backoff*2, s.cfg.MaxBackoff)
		}
		resetTimer(mlagTimer, s.syncMLAG(ctx))
	}
}

// retryBackoff asks Run to retry with exponential backoff.
const retryBackoff = time.Duration(-1)

// current returns the watched SwitchConfig, or nil.
func (s *Switchlet) current() *api.SwitchConfig {
	obj, ok, err := s.informer.GetStore().GetByKey(s.cfg.Namespace + "/" + s.cfg.ObjectName)
	if err != nil || !ok {
		return nil
	}
	sc, ok := obj.(*api.SwitchConfig)
	if !ok {
		return nil
	}
	return sc.DeepCopy()
}

// Sync runs one pass over the watched SwitchConfig. It returns 0 when
// nothing is left to do until the object changes, a positive duration to
// look again after it, or retryBackoff.
func (s *Switchlet) Sync(ctx context.Context) time.Duration {
	sc := s.current()
	if sc == nil {
		return 0
	}
	st := sc.Status.DeepCopy()
	s.base(st)
	gen := sc.Generation
	engine, err := s.cfg.Applier.EngineStatus(ctx)
	if err != nil {
		s.cfg.Logf("reading the transaction journal: %v", err)
		return retryBackoff
	}
	if a := engine.Applied; a != nil && a.UID == string(sc.UID) && a.Number > st.AppliedGeneration {
		st.AppliedGeneration = a.Number
	}
	// resend is set when the applied generation is sent again with the
	// operator's confirmation of its claims. It stays running whatever
	// becomes of that: a refusal or a rollback is reported next to it, never
	// as the generation not being applied.
	resend := false
	notApplied := func(reason, message string) {
		if resend {
			markApplied(st, gen, ownershipUnknownNote(gen)+"; sending it again with the confirmation did not succeed: "+message)
			return
		}
		markNotApplied(st, gen, reason, message)
	}
	switch {
	case gen <= 0:
		return s.write(ctx, sc, st, 0)
	case engine.Applied != nil && engine.Applied.UID == string(sc.UID) && engine.Applied.Number == gen:
		retry, done := s.syncApplied(ctx, sc, st, engine)
		if done {
			return s.syncVLANs(ctx, sc, retry)
		}
		resend = true
	case engine.Failed != nil && engine.Failed.Generation.UID == string(sc.UID) && engine.Failed.Generation.Number == gen && engine.Entry == nil:
		markFailed(st, gen, engine.Failed.Reason)
		return s.write(ctx, sc, st, 0)
	case !SchemaSupported(sc.Spec.SchemaVersion):
		markNotApplied(st, gen, ReasonUnsupportedSchema, fmt.Sprintf("spec.schemaVersion %d is not supported; supported: %v", sc.Spec.SchemaVersion, SupportedSchemaVersions))
		return s.write(ctx, sc, st, 0)
	}
	// What is reported above needs no write to the switch. From here on a
	// transaction would start; one that is in flight already is finished by
	// the engine and the watchdog, which know no pause.
	claims, err := s.claimsUnlessPaused(ctx, sc)
	if err != nil {
		return s.notStarted(ctx, sc, st, err, notApplied)
	}
	if foreign := ForeignClaims(claims); len(foreign) > 0 {
		notApplied(ReasonForeignJournalRecords, fmt.Sprintf("the journals of the switch hold records that no switchlet wrote (%s); the switchlet does not take their configuration over. Install SONiC on the switch again through ONIE, which clears the journals", truncate(fmt.Sprint(foreign), 512)))
		return s.write(ctx, sc, st, 5*time.Minute)
	}
	var secrets *SecretValues
	if keys := ReferencedSecretKeys(&sc.Spec); len(keys) > 0 {
		secrets, err = s.secretValues(ctx, keys)
		if err != nil && !errors.Is(err, errSecretMissing) {
			// Not an answer about the Secret: retry without reporting a
			// reason that may be wrong.
			s.cfg.Logf("not applying generation %d: %v; retrying", gen, err)
			s.refused(err)
			return retryBackoff
		}
		if err != nil {
			notApplied(ReasonSecretMissing, err.Error())
			if r := s.write(ctx, sc, st, 0); r != 0 {
				return r
			}
			return retryBackoff
		}
	}
	d, refused, err := s.derive(ctx, sc, secrets)
	if err != nil {
		s.cfg.Logf("not applying generation %d: %v", gen, err)
		return retryBackoff
	}
	if refused != nil {
		notApplied(refused.reason, refused.message)
		return s.write(ctx, sc, st, refused.retry)
	}
	// The generation is applied only when it is still current and the API
	// is reachable now: commit-confirm needs a status write within the
	// deadline, and an outage would roll the generation back.
	if err := s.probe(ctx, sc); err != nil {
		return s.notStarted(ctx, sc, st, err, notApplied)
	}
	if !s.reportInconclusive(ctx, sc, st, notApplied) {
		return retryBackoff
	}
	s.mu.Lock()
	s.uid = sc.UID
	s.mu.Unlock()
	s.cfg.Logf("applying SwitchConfig %s/%s generation %d (%d entries)", sc.Namespace, sc.Name, gen, len(d.Entries))
	if !s.applying.TryLock() {
		s.cfg.Logf("not applying generation %d while a reboot runs", gen)
		return retryBackoff
	}
	resumeFacts := s.facts.hold()
	res, err := s.cfg.Applier.ApplySwitchConfig(ctx, d)
	resumeFacts()
	s.applying.Unlock()
	if err != nil {
		notApplied(ReasonNotApplied, err.Error())
		_ = s.write(ctx, sc, st, 0)
		return retryBackoff
	}
	return s.report(ctx, sc, st, res, resend, notApplied)
}

// refusal is why a generation is not applied, and when to look again.
type refusal struct {
	reason, message string
	retry           time.Duration
}

// derive returns the delivery of sc, or why the switchlet refuses it. An
// error is no answer about sc: it is retried and not reported.
func (s *Switchlet) derive(ctx context.Context, sc *api.SwitchConfig, secrets *SecretValues) (*swtypes.SwitchConfigDelivery, *refusal, error) {
	if len(sc.Spec.Breakouts) > 0 && !s.cfg.Breakouts {
		return nil, &refusal{reason: ReasonNotSupportedBySwitchlet, message: breakoutsRefused}, nil
	}
	d, err := Translate(sc, confirmedOwnership(sc), secrets)
	if err != nil {
		reason := ReasonInvalidSpec
		var unsupported *UnsupportedError
		if errors.As(err, &unsupported) {
			reason = ReasonNotSupportedBySwitchlet
		}
		return nil, &refusal{reason: reason, message: err.Error()}, nil
	}
	mismatch, err := s.checkRoutingMode(ctx, sc)
	if err != nil {
		return nil, nil, fmt.Errorf("reading the routing mode: %w", err)
	}
	if mismatch != "" {
		// The mode is changed on the switch, not by a new generation.
		return nil, &refusal{reason: ReasonRoutingModeMismatch, message: mismatch, retry: 5 * time.Minute}, nil
	}
	return d, nil, nil
}

// checkRoutingMode compares spec.system.frrMode with the mode the switch is
// configured for. The switchlet never changes the mode: that is a migration
// of the running routing configuration. It returns why the generation is not
// applied, or "".
func (s *Switchlet) checkRoutingMode(ctx context.Context, sc *api.SwitchConfig) (string, error) {
	if sc.Spec.System == nil || sc.Spec.System.FRRMode == "" {
		return "", nil
	}
	want := sc.Spec.System.FRRMode
	have, err := s.cfg.Applier.RoutingMode(ctx)
	if err != nil || have == want {
		return "", err
	}
	if have == "" {
		have = "neither Unified nor Traditional"
	}
	return fmt.Sprintf("spec.system.frrMode is %s, but the switch is configured for %s (docker_routing_config_mode and frr_mgmt_framework_config of DEVICE_METADATA|localhost in CONFIG_DB); the switchlet does not change the mode. Provision the switch with %s", want, have, want), nil
}

// report reports the switchlet's answer to one generation. resend and
// notApplied are those of Sync.
func (s *Switchlet) report(ctx context.Context, sc *api.SwitchConfig, st *api.SwitchConfigStatus, res ApplyResult, resend bool, notApplied func(reason, message string)) time.Duration {
	gen := sc.Generation
	switch res.Code {
	case 0:
		st.AppliedGeneration = gen
		s.cfg.Logf("generation %d applied, confirmed and persisted", gen)
		if res.Ownership == swtypes.OwnershipUnknown {
			markApplied(st, gen, ownershipUnknownNote(gen))
			return s.syncVLANs(ctx, sc, s.write(ctx, sc, st, 0))
		}
		s.blocked = newBlockedDeletes(sc, res.DeleteBlocked)
		return s.syncVLANs(ctx, sc, s.reportApplied(ctx, sc, st))
	case swerrors.ROLLED_BACK:
		if resend {
			// The rollback restored the generation, which stays applied.
			markApplied(st, gen, confirmationRolledBackNote(gen, res.Message))
			s.cfg.Logf("sending generation %d again with the confirmation of its claims rolled back: %s", gen, res.Message)
			return s.write(ctx, sc, st, 0)
		}
		markFailed(st, gen, res.Message)
		s.cfg.Logf("generation %d rolled back: %s", gen, res.Message)
		return s.write(ctx, sc, st, 0)
	case swerrors.NETWORK_OPERATION_PENDING:
		notApplied(ReasonOperationPending, res.Message)
	case swerrors.INCONCLUSIVE:
		s.cfg.Logf("generation %d not applied: %s", gen, res.Message)
		s.keepInconclusive(sc, res.Message)
		s.reportInconclusive(ctx, sc, st, notApplied)
		return retryBackoff
	default:
		notApplied(ReasonNotApplied, res.Message)
	}
	s.cfg.Logf("generation %d not applied: %s", gen, res.Message)
	_ = s.write(ctx, sc, st, 0)
	return retryBackoff
}

// syncApplied reports the generation the engine applied. It returns done
// false when the generation is to be sent again: the switchlet lost its
// ownership record and the operator confirmed the claims of this
// generation, so that the switchlet records them and deletes dropped claims
// again from the next generation. Until then the OwnershipUnknown warning
// stays on every pass.
//
// The generation is sent again at most once. If that transaction rolled
// back, the engine latched the generation number although the generation
// itself stays applied: the rollback restored it. It is then reported as
// applied with the warning and the reason, not as rolled back, and not sent
// again; the claims can be confirmed with the next generation.
func (s *Switchlet) syncApplied(ctx context.Context, sc *api.SwitchConfig, st *api.SwitchConfigStatus, engine txn.Status) (time.Duration, bool) {
	gen := sc.Generation
	unknown, err := s.cfg.Applier.OwnershipUnknown(ctx)
	switch {
	case err != nil:
		s.cfg.Logf("reading the ownership record: %v", err)
		return retryBackoff, true
	case !unknown:
		return s.reportApplied(ctx, sc, st), true
	case confirmedOwnership(sc) != gen:
		markApplied(st, gen, ownershipUnknownNote(gen))
		return s.write(ctx, sc, st, 0), true
	case engine.Failed != nil && engine.Failed.Generation.UID == string(sc.UID) && engine.Failed.Generation.Number == gen:
		markApplied(st, gen, confirmationRolledBackNote(gen, engine.Failed.Reason))
		return s.write(ctx, sc, st, 0), true
	case engine.Entry != nil:
		// The confirmation's transaction is still in flight (or rolling
		// back); the engine reports its outcome on a later pass.
		return retryBackoff, true
	}
	s.cfg.Logf("the operator confirmed the claims of generation %d; sending it again with the confirmation", gen)
	return 0, false
}

// confirmationRolledBackNote tells the operator that sending gen again with
// the confirmation of its claims rolled back.
func confirmationRolledBackNote(gen int64, why string) string {
	return fmt.Sprintf("the switch lost its record of owned configuration and deletes nothing. Sending generation %d again with the operator's confirmation of its claims was rolled back (%s); generation %d stays applied, and it is not sent again. Confirm the claims of the next generation instead: change the SwitchConfig and annotate it with %s=<new generation>", gen, why, gen, ConfirmOwnershipAnnotation)
}

// base sets what the switchlet reports about itself.
func (s *Switchlet) base(st *api.SwitchConfigStatus) {
	st.SupportedSchemaVersions = slices.Clone(SupportedSchemaVersions)
	drv := Driver
	drv.Capabilities = slices.Clone(Driver.Capabilities)
	if s.cfg.VLANs != nil {
		if s.cfg.VLANDeletion {
			drv.Capabilities = append(drv.Capabilities, api.SwitchConfigCapabilityVLANDeletion)
			if s.cfg.Claimer != nil && s.cfg.Commander != nil {
				drv.Capabilities = append(drv.Capabilities, api.SwitchConfigCapabilityVLANClaim)
			}
		}
		drv.Capabilities = append(drv.Capabilities, api.SwitchConfigCapabilityVLANOwnership)
	}
	if s.cfg.Breakouts {
		drv.Capabilities = append(drv.Capabilities, api.SwitchConfigCapabilityBreakout)
	}
	if s.upgradesEnabled() {
		drv.Capabilities = append(drv.Capabilities, api.SwitchConfigCapabilitySwitchletUpgrade)
		if s.upgrades.watchdog.Load() {
			drv.Capabilities = append(drv.Capabilities, api.SwitchConfigCapabilityWatchdogUpgrade)
		}
	}
	if s.commands != nil {
		// Import is a SwitchCommand: without them the switch cannot run it.
		drv.Capabilities = append(drv.Capabilities, api.SwitchConfigCapabilityImport)
	}
	drv.Version = s.cfg.DriverVersion
	st.Driver = &drv
}

func setConditions(st *api.SwitchConfigStatus, gen int64, status metav1.ConditionStatus, reason, message string, conditionTypes ...string) {
	for _, t := range conditionTypes {
		meta.SetStatusCondition(&st.Conditions, metav1.Condition{Type: t, Status: status, Reason: reason, Message: truncate(message, 2048), ObservedGeneration: gen})
	}
}

func appliedMessage(gen int64) string {
	return fmt.Sprintf("Generation %d was applied, verified, confirmed and persisted by the switchlet", gen)
}

func markApplied(st *api.SwitchConfigStatus, gen int64, note string) {
	st.AttemptedGeneration, st.AppliedGeneration = gen, gen
	reason, message := ReasonApplied, appliedMessage(gen)
	setConditions(st, gen, metav1.ConditionTrue, reason, message, api.SwitchConfigConditionRunning, api.SwitchConfigConditionPersisted)
	if note != "" {
		reason, message = ReasonOwnershipUnknown, message+"; "+note
	}
	setConditions(st, gen, metav1.ConditionTrue, reason, message, api.SwitchConfigConditionConfigured)
}

// ownershipUnknownNote tells the operator how to confirm the claims of gen.
func ownershipUnknownNote(gen int64) string {
	return fmt.Sprintf("the switch lost its record of owned configuration and deletes nothing until an operator confirms the claims of this generation: annotate this SwitchConfig with %s=%d", ConfirmOwnershipAnnotation, gen)
}

func markFailed(st *api.SwitchConfigStatus, gen int64, why string) {
	st.AttemptedGeneration, st.FailedGeneration = gen, gen
	setConditions(st, gen, metav1.ConditionFalse, ReasonRolledBack,
		fmt.Sprintf("Generation %d was rolled back and is not attempted again until the SwitchConfig changes: %s", gen, why),
		api.SwitchConfigConditionConfigured, api.SwitchConfigConditionRunning, api.SwitchConfigConditionPersisted)
}

func markNotApplied(st *api.SwitchConfigStatus, gen int64, reason, message string) {
	setConditions(st, gen, metav1.ConditionFalse, reason, fmt.Sprintf("Generation %d is not applied: %s", gen, message), api.SwitchConfigConditionConfigured)
	setConditions(st, gen, metav1.ConditionUnknown, reason, fmt.Sprintf("Generation %d is not applied", gen), api.SwitchConfigConditionRunning, api.SwitchConfigConditionPersisted)
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n-3] + "..."
	}
	return s
}

// write patches the status if it differs from what the watch last saw. It
// returns after, or retryBackoff when the write failed.
func (s *Switchlet) write(ctx context.Context, sc *api.SwitchConfig, st *api.SwitchConfigStatus, after time.Duration) time.Duration {
	if equality.Semantic.DeepEqual(&sc.Status, st) {
		return after
	}
	if err := patchStatus(ctx, s.clients, s.cfg.RequestTimeout, sc.Namespace, sc.Name, sc.UID, map[string]any{
		"appliedGeneration":       st.AppliedGeneration,
		"attemptedGeneration":     st.AttemptedGeneration,
		"failedGeneration":        st.FailedGeneration,
		"supportedSchemaVersions": st.SupportedSchemaVersions,
		"driver":                  st.Driver,
		"conditions":              st.Conditions,
	}); err != nil {
		s.cfg.Logf("writing SwitchConfig status: %v", err)
		return retryBackoff
	}
	return after
}

// ErrReplaced is returned by a status write for a SwitchConfig that was
// deleted, or deleted and created again under the same name: the status of
// one object must never be written onto another.
var ErrReplaced = errors.New("the SwitchConfig was replaced")

// statusWriteAttempts bounds the retries of a status write that lost a race
// with another writer of the same SwitchConfig.
const statusWriteAttempts = 5

// patchStatus merge-patches the status of the SwitchConfig with uid. A merge
// patch of a CRD's status subresource drops metadata.uid, so the UID is not
// a precondition by itself: the object is read first, its UID compared, and
// the patch carries the resourceVersion that was read. kube-apiserver
// refuses a patch whose resourceVersion is not the current one with a
// Conflict, so an object that was replaced between the read and the write
// is never written; a Conflict from an unrelated change is retried with a
// fresh read.
func patchStatus(ctx context.Context, k *kubeClients, timeout time.Duration, namespace, name string, uid types.UID, status map[string]any) error {
	if uid == "" {
		return errors.New("status write without the SwitchConfig's UID")
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for attempt := 1; ; attempt++ {
		cur := &api.SwitchConfig{}
		err := k.switchConfigs.Get().Namespace(namespace).Resource("switchconfigs").Name(name).Do(ctx).Into(cur)
		if apierrors.IsNotFound(err) {
			return fmt.Errorf("%w: SwitchConfig %s/%s with UID %s no longer exists", ErrReplaced, namespace, name, uid)
		}
		if err != nil {
			return err
		}
		if cur.UID != uid {
			return fmt.Errorf("%w: SwitchConfig %s/%s now has UID %s, not %s", ErrReplaced, namespace, name, cur.UID, uid)
		}
		err = patchStatusVersion(ctx, k, namespace, name, uid, cur.ResourceVersion, status)
		if !apierrors.IsConflict(err) || attempt >= statusWriteAttempts {
			return err
		}
	}
}

// patchStatusVersion merge-patches the status of the SwitchConfig only if
// it is still at resourceVersion.
func patchStatusVersion(ctx context.Context, k *kubeClients, namespace, name string, uid types.UID, resourceVersion string, status map[string]any) error {
	if resourceVersion == "" {
		return errors.New("status write without a resourceVersion precondition")
	}
	body, err := json.Marshal(map[string]any{"metadata": map[string]any{"uid": uid, "resourceVersion": resourceVersion}, "status": status})
	if err != nil {
		return err
	}
	return k.switchConfigs.Patch(types.MergePatchType).Namespace(namespace).Resource("switchconfigs").Name(name).SubResource("status").Body(body).Do(ctx).Error()
}

// probe reads the SwitchConfig over a new connection and checks that the
// generation is still the current one and that the switch is not paused by now
// (errSwitchPaused).
func (s *Switchlet) probe(ctx context.Context, sc *api.SwitchConfig) error {
	k, err := newKubeClients(s.cfg.Endpoint, s.cfg.Credentials, s.cfg.RequestTimeout)
	if err != nil {
		return err
	}
	defer k.close()
	got := &api.SwitchConfig{}
	if err := k.switchConfigs.Get().Namespace(sc.Namespace).Resource("switchconfigs").Name(sc.Name).Do(ctx).Into(got); err != nil {
		return fmt.Errorf("kube-apiserver is not reachable: %w", err)
	}
	if got.UID != sc.UID || got.Generation != sc.Generation {
		return fmt.Errorf("SwitchConfig changed to generation %d while it was being prepared", got.Generation)
	}
	return pausedBy(got)
}

// Confirm is the transaction engine's confirmation of generation g: it writes
// status.attemptedGeneration over a new connection to kube-apiserver. A
// successful write shows that the applied generation kept the switch's path
// to the API and its credentials working. The write is refused, and the
// generation is not confirmed, when the SwitchConfig of g was deleted or
// replaced under the same name (see patchStatus).
func (s *Switchlet) Confirm(ctx context.Context, g txn.Generation) error {
	if g.UID == "" || g.Number <= 0 {
		return errors.New("confirmation of an unidentified generation")
	}
	s.mu.Lock()
	uid := s.uid
	s.mu.Unlock()
	if uid != "" && string(uid) != g.UID {
		return fmt.Errorf("generation %s is not of the watched SwitchConfig", g)
	}
	k, err := newKubeClients(s.cfg.Endpoint, s.cfg.Credentials, s.cfg.RequestTimeout)
	if err != nil {
		return err
	}
	defer k.close()
	return patchStatus(ctx, k, s.cfg.RequestTimeout, s.cfg.Namespace, s.cfg.ObjectName, types.UID(g.UID), map[string]any{"attemptedGeneration": g.Number})
}

// errSecretMissing marks a Secret or referenced key that does not exist.
var errSecretMissing = errors.New("secret missing")

// secretValues reads the referenced keys of the switch's own Secret. A
// Secret or key that does not exist is errSecretMissing; any other error is
// returned as it is.
func (s *Switchlet) secretValues(ctx context.Context, keys []string) (*SecretValues, error) {
	ctx, cancel := context.WithTimeout(ctx, s.cfg.RequestTimeout)
	defer cancel()
	secret, err := s.clients.core.CoreV1().Secrets(s.cfg.Namespace).Get(ctx, s.cfg.ObjectName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("%w: the Secret %s/%s does not exist", errSecretMissing, s.cfg.Namespace, s.cfg.ObjectName)
	}
	if err != nil {
		return nil, fmt.Errorf("read Secret %s/%s: %w", s.cfg.Namespace, s.cfg.ObjectName, err)
	}
	out := &SecretValues{Values: map[string][]byte{}, Version: secret.ResourceVersion}
	var missing []string
	for _, k := range keys {
		v, ok := secret.Data[k]
		if !ok {
			missing = append(missing, k)
			continue
		}
		out.Values[k] = v
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("%w: the Secret %s/%s has no key %v", errSecretMissing, s.cfg.Namespace, s.cfg.ObjectName, missing)
	}
	return out, nil
}

// heartbeat renews the switch's Lease. The switchlet never creates it: the
// approver does, because create cannot be restricted by name.
func (s *Switchlet) heartbeat(ctx context.Context) {
	for {
		if err := s.RenewLease(ctx); err == nil || ctx.Err() == nil {
			s.leaseRenewed(err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(s.cfg.RenewInterval):
		}
	}
}

// leaseRenewed judges the outcome of one Lease renewal. The GET of the
// switch's own Lease is the probe of its identity: RBAC grants it to every
// enrolled identity (the per-switch Role), and no admission policy sees a
// read. Refused with 401 or 403, kube-apiserver does not accept the
// credential; answered, it does, also when the update that follows is
// refused (an admission policy, a Role not granted yet).
//
// The evidence is recorded before refused wakes rotation: a rotation woken
// by this refusal must find it, or it would not re-enroll as another Switch
// object until its next identity interval.
func (s *Switchlet) leaseRenewed(err error) {
	if err == nil {
		s.identityAccepted()
		return
	}
	s.cfg.Logf("renewing Lease %s/%s: %v", s.cfg.Namespace, s.cfg.ObjectName, err)
	var read *leaseReadError
	switch {
	case errors.As(err, &read) && (apierrors.IsUnauthorized(err) || apierrors.IsForbidden(err)):
		s.identityRefusal()
	case !errors.As(err, &read) && !apierrors.IsUnauthorized(err):
		// The GET was answered: the credential is accepted.
		s.identityAccepted()
	}
	s.refused(err)
}

// leaseReadError is a failed GET of the switch's own Lease.
type leaseReadError struct{ err error }

func (e *leaseReadError) Error() string { return "read Lease: " + e.err.Error() }
func (e *leaseReadError) Unwrap() error { return e.err }

// RenewLease renews the Lease once, with a GET and an update. A failed GET
// is a *leaseReadError.
func (s *Switchlet) RenewLease(ctx context.Context) error {
	return s.renewLease(ctx, s.clients.core)
}

func (s *Switchlet) renewLease(ctx context.Context, core kubernetes.Interface) error {
	ctx, cancel := context.WithTimeout(ctx, s.cfg.RequestTimeout)
	defer cancel()
	leases := core.CoordinationV1().Leases(s.cfg.Namespace)
	lease, err := leases.Get(ctx, s.cfg.ObjectName, metav1.GetOptions{})
	if err != nil {
		return &leaseReadError{err: err}
	}
	now := metav1.NewMicroTime(s.cfg.Now())
	holder := s.Username()
	seconds := int32(s.cfg.LeaseDuration / time.Second)
	if lease.Spec.HolderIdentity == nil || *lease.Spec.HolderIdentity != holder || lease.Spec.AcquireTime == nil {
		lease.Spec.AcquireTime = &now
	}
	lease.Spec.HolderIdentity, lease.Spec.LeaseDurationSeconds, lease.Spec.RenewTime = &holder, &seconds, &now
	if _, leaf := s.cfg.Credentials.Current(); leaf != nil {
		if lease.Annotations == nil {
			lease.Annotations = map[string]string{}
		}
		lease.Annotations[api.LeaseAnnotationClientCertificateNotAfter] = leaf.NotAfter.UTC().Format(time.RFC3339)
	}
	_, err = leases.Update(ctx, lease, metav1.UpdateOptions{})
	return err
}

// rotate renews the client certificate at two thirds of its lifetime,
// re-enrolls once it expired, and re-enrolls when the enrollment bootstrap
// names a new identity for this switch.
func (s *Switchlet) rotate(ctx context.Context) {
	r := s.cfg.Renewal
	retry, blocked, interval, reenrollTimeout := r.Retry, r.BlockedRetry, r.IdentityInterval, r.ReenrollTimeout
	if retry <= 0 {
		retry = time.Minute
	}
	if reenrollTimeout <= 0 {
		reenrollTimeout = 2 * time.Minute
	}
	if blocked <= 0 {
		blocked = time.Hour
	}
	if interval <= 0 {
		interval = time.Minute
	}
	renewals := &renewer{cs: s.clients.core, creds: s.cfg.Credentials, switchName: s.cfg.Name}
	// wait waits d, but no longer than the identity interval, and returns
	// early when a refused request asks for an identity check. It returns
	// false once ctx ended.
	wait := func(d time.Duration) bool {
		if r.Identity != nil {
			d = min(d, interval)
		}
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-ctx.Done():
			return false
		case <-t.C:
		case <-s.identityWake:
		}
		return true
	}
	for {
		_, leaf := s.cfg.Credentials.Current()
		now := s.cfg.Now()
		if !Expired(leaf, now) && r.Reenroll != nil {
			if handled, ok := s.reenrollAsNewIdentity(ctx, leaf.Subject.CommonName, retry, reenrollTimeout); !ok {
				return
			} else if handled {
				continue
			}
		}
		if NotYetValid(leaf, now) {
			// Clock skew, not expiry: re-enrolling would fetch the same
			// certificate. Keep it and look again once the clock may have
			// been corrected.
			problem := ClockBehind(leaf, now)
			s.mu.Lock()
			s.renewalProblem = problem
			s.mu.Unlock()
			s.cfg.Logf("%v", problem)
			if !wait(min(leaf.NotBefore.Sub(now), retry)) {
				return
			}
			continue
		}
		if Expired(leaf, now) {
			if r.Reenroll == nil {
				s.cfg.Logf("the client certificate expired and re-enrollment is not configured")
				return
			}
			why := "there is no client certificate"
			if leaf != nil {
				why = "the client certificate expired at " + leaf.NotAfter.UTC().Format(time.RFC3339)
			}
			s.cfg.Logf("%s; re-enrolling with the existing key. This needs a new provisioning window (spec.enrollment.reopenWindow or spec.provisioningGeneration) and a ZTP run on the switch that writes its join token", why)
			if err := r.Reenroll(ctx); err != nil {
				if ctx.Err() != nil {
					return
				}
				// Reenroll returns only on success or once ctx ended; the
				// wait guards an implementation that gives up earlier.
				s.cfg.Logf("re-enrollment: %v", err)
				if !sleep(ctx, retry) {
					return
				}
				continue
			}
			s.reconnect("re-enrolled")
			// If it ends Run, the next wait returns.
			s.objectsRenamed(ctx)
			continue
		}
		if d := RenewAt(leaf).Sub(now); d > 0 {
			if !wait(min(d, leaf.NotAfter.Sub(now))) {
				return
			}
			continue
		}
		err := s.renewOnce(ctx, renewals, leaf)
		switch {
		case err == nil:
			_, leaf = s.cfg.Credentials.Current()
			s.cfg.Logf("client certificate renewed; valid until %s", leaf.NotAfter.UTC().Format(time.RFC3339))
			s.reconnect("renewed the client certificate")
			continue
		case errors.Is(err, ErrRenewalUnreadable):
			s.cfg.Logf("certificate renewal blocked: %v; keeping the current certificate until %s", err, leaf.NotAfter.UTC().Format(time.RFC3339))
			if !wait(min(blocked, max(leaf.NotAfter.Sub(s.cfg.Now()), time.Second))) {
				return
			}
		case errors.Is(err, errRenewalPending):
			if !sleep(ctx, min(retry, 10*time.Second)) {
				return
			}
		default:
			s.cfg.Logf("certificate renewal: %v", err)
			if !sleep(ctx, retry) {
				return
			}
		}
	}
}

// renewOnce runs one renewal attempt for the current certificate leaf and
// installs the renewed certificate once it is issued.
func (s *Switchlet) renewOnce(ctx context.Context, renewals *renewer, leaf *x509.Certificate) error {
	username := s.Username()
	pem, err := renewals.renew(ctx, username, leaf.NotAfter.Sub(leaf.NotBefore))
	if err == nil {
		err = s.cfg.Credentials.InstallRenewal(pem, username)
	}
	if err == nil {
		renewals.collected(ctx)
	}
	s.mu.Lock()
	s.renewalProblem = err
	s.mu.Unlock()
	return err
}

// reenrollAsNewIdentity re-enrolls when the enrollment bootstrap names a
// newer identity of this switch than current (bootstrapIdentityChanged).
// One attempt is bounded by timeout: the current certificate is still
// valid, and while the new identity cannot be enrolled (a spent or refused
// join token, an unreachable provisioning server) rotation goes on renewing
// it and tries again after retry. Nothing is installed unless the attempt
// succeeds. handled reports that it re-enrolled; ok is false once ctx ended.
func (s *Switchlet) reenrollAsNewIdentity(ctx context.Context, current string, retry, timeout time.Duration) (handled, ok bool) {
	if time.Now().Before(s.identityRetryAt) {
		return false, true
	}
	username, changed := s.bootstrapIdentityChanged(current)
	if !changed {
		return false, true
	}
	s.cfg.Logf("the enrollment bootstrap names identity %s, the client certificate is for %s: the cluster replaced this switch's identity (spec.provisioningGeneration); re-enrolling as %s with the existing key", username, current, username)
	attempt, cancel := context.WithTimeout(ctx, timeout)
	err := s.cfg.Renewal.Reenroll(attempt)
	cancel()
	if err != nil {
		if ctx.Err() != nil {
			return false, false
		}
		s.identityRetryAt = time.Now().Add(retry)
		s.cfg.Logf("re-enrollment as %s: %v; keeping the current certificate for %s, renewing it when due, and trying again in %s", username, err, current, retry)
		return false, true
	}
	s.identityRetryAt = time.Time{}
	s.reconnect("re-enrolled as " + s.Username())
	return true, !s.objectsRenamed(ctx)
}

// objectsRenamed ends Run if the certificate that was just installed is for an
// identity whose objects have another name. It waits for a generation that is
// being applied: that one is rolled back, because it can no longer be
// confirmed, and the switchlet must not end in the middle of it. applying
// stays locked, so that no other one starts.
func (s *Switchlet) objectsRenamed(ctx context.Context) bool {
	name, err := s.cfg.Credentials.ObjectName(s.Username())
	if err != nil {
		s.cfg.Logf("reading the name of the objects of %s: %v", s.Username(), err)
		return false
	}
	if name == "" || name == s.cfg.ObjectName {
		return false
	}
	s.cfg.Logf("the objects of %s are named %s, not %s; starting again for them", s.Username(), name, s.cfg.ObjectName)
	for !s.applying.TryLock() {
		if !sleep(ctx, 100*time.Millisecond) {
			return true
		}
	}
	s.stop(ErrObjectsRenamed)
	return true
}

// bootstrapIdentityChanged reads the enrollment bootstrap and reports the
// identity it names when this switchlet should re-enroll as it. ZTP writes
// such a bootstrap after the operator bumped spec.provisioningGeneration,
// which revokes current: every request is then refused with 403, and only
// re-enrolling as the new identity lets the switchlet reach kube-apiserver
// again.
//
// Identities are switch:<name>:<tag>:<generation>; the tag is that of the
// Switch object. A bootstrap of the same object re-enrolls only for a
// strictly newer generation: one for the same or an earlier generation is
// stale (an earlier ZTP run, a restored file) and must not replace a newer
// identity. A bootstrap of another object of the same name (the Switch was
// deleted and created again) cannot be ordered against current; it
// re-enrolls only while kube-apiserver refuses current, as it does once the
// object current belongs to is gone. A certificate whose identity does not
// parse (the format before tags) is replaced by any other bootstrap identity
// of this switch. A bootstrap that cannot be read or names another switch is
// logged once and changes nothing.
func (s *Switchlet) bootstrapIdentityChanged(current string) (string, bool) {
	r := s.cfg.Renewal
	if r.Identity == nil {
		return "", false
	}
	name, username, err := r.Identity()
	problem := ""
	switch {
	case err != nil:
		problem = fmt.Sprintf("reading the enrollment bootstrap's identity: %v", err)
	case name != s.cfg.Name:
		problem = fmt.Sprintf("the enrollment bootstrap names switch %q, this switchlet runs for %q; restart the switchlet to run as the bootstrap's switch", name, s.cfg.Name)
	case username == "" || username == current:
	default:
		problem = s.identityOrder(username, current)
	}
	s.mu.Lock()
	logProblem := problem != "" && problem != s.identityProblem
	s.identityProblem = problem
	s.mu.Unlock()
	if logProblem {
		s.cfg.Logf("%s", problem)
	}
	if problem != "" || username == "" || username == current {
		return "", false
	}
	return username, true
}

// identityOrder returns why the switchlet does not re-enroll as username,
// another identity than current, or "".
func (s *Switchlet) identityOrder(username, current string) string {
	switch CompareIdentity(username, current, s.cfg.Name) {
	case IdentityNewer:
		return ""
	case IdentityNotNewer:
		return fmt.Sprintf("the enrollment bootstrap names %s, which is not a newer provisioning generation than the client certificate's %s; keeping it. The bootstrap is stale: run ZTP again to write the current one", username, current)
	case IdentityOtherObject:
		if s.identityRefused() {
			return ""
		}
		return fmt.Sprintf("the enrollment bootstrap names %s of another Switch object than the client certificate's %s; keeping %s while kube-apiserver accepts it, and re-enrolling as the bootstrap's once it refuses it", username, current, current)
	default:
		return fmt.Sprintf("the enrollment bootstrap names %q, which is no identity of switch %q; keeping %s", username, s.cfg.Name, current)
	}
}

// IdentityRelation is how a switch identity relates to the identity of the
// current client certificate.
type IdentityRelation int

const (
	// IdentityInvalid: next is no identity of the switch.
	IdentityInvalid IdentityRelation = iota
	// IdentityNewer: next is a newer provisioning generation of the same
	// Switch object, or current is no identity of this switch in the
	// current format. Re-enroll as next.
	IdentityNewer
	// IdentityNotNewer: next is current, or an earlier generation of the
	// same Switch object. Keep current.
	IdentityNotNewer
	// IdentityOtherObject: next belongs to another Switch object of the
	// same name; the two cannot be ordered.
	IdentityOtherObject
)

// CompareIdentity relates next, a switch identity
// switch:<name>:<tag>:<generation> of switch name, to current.
func CompareIdentity(next, current, name string) IdentityRelation {
	n, ok := enrollment.ParseSwitchUsername(next)
	if !ok || n.Name != name {
		return IdentityInvalid
	}
	c, ok := enrollment.ParseSwitchUsername(current)
	switch {
	case !ok || c.Name != n.Name:
		// Not an identity of this switch at all: it cannot serve it.
		return IdentityNewer
	case n.Tag != c.Tag:
		return IdentityOtherObject
	case n.Generation > c.Generation:
		return IdentityNewer
	default:
		return IdentityNotNewer
	}
}

// refused handles an error of a request to kube-apiserver: a 401 may have
// run over a connection with an earlier certificate, and a 401 or 403 may
// mean that the cluster replaced this switch's identity, so rotation reads
// the bootstrap's identity at once.
//
// Only a 401 Unauthorized says that kube-apiserver does not accept the
// credential. A 403 from any request is no such evidence: admission
// policies (config/switch-access/switch_policy.yaml) and RBAC refuse
// requests of a valid identity with 403 too, for example a Lease update a
// policy denies or a Role the approver has not created yet. The heartbeat's
// read of the switch's own Lease (leaseRenewed) is the probe that decides
// for a 403.
func (s *Switchlet) refused(err error) {
	s.reconnectIfRefused(err)
	if apierrors.IsUnauthorized(err) {
		s.identityRefusal()
	}
	if apierrors.IsUnauthorized(err) || apierrors.IsForbidden(err) {
		select {
		case s.identityWake <- struct{}{}:
		default:
		}
	}
}

// identityRefusal records evidence that kube-apiserver does not accept the
// switch's credential.
func (s *Switchlet) identityRefusal() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.identityRefusedAt = time.Now()
}

// identityAccepted records that kube-apiserver accepted the credential.
func (s *Switchlet) identityAccepted() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.identityRefusedAt = time.Time{}
}

// identityRefused reports whether kube-apiserver refused the switch's
// credential recently: within identityRefusalEvidence of the last evidence.
// The heartbeat renews that evidence every renew interval while the refusal
// lasts; without fresh evidence it lapses.
func (s *Switchlet) identityRefused() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.identityRefusedAt.IsZero() && time.Since(s.identityRefusedAt) < s.identityRefusalEvidence()
}

// identityRefusalEvidence is how long one refusal of the credential counts:
// three renew intervals, at least 30 seconds.
func (s *Switchlet) identityRefusalEvidence() time.Duration {
	return max(3*s.cfg.RenewInterval, 30*time.Second)
}

// reconnect drops every connection of the switchlet's pool, also the one
// that carries the open watch, so that the watch, the Lease renewals and
// every later request handshake again with the certificate the store holds
// now. A connection keeps the certificate of its handshake, and
// kube-apiserver does not end an established watch when that certificate
// expires: without this, a renewed or re-enrolled switch would keep using
// the old certificate on its multiplexed HTTP/2 connection, which the
// heartbeat keeps from ever idling out.
//
// Nothing on the switch changes: the informer keeps its cache and resumes
// the watch on a new connection, Sync applies a generation only when the
// transaction engine has not applied it, and a deleted SwitchConfig is never
// an instruction to remove configuration. A request in flight on a dropped
// connection fails and is retried like any other failed request; Confirm
// and probe use pools of their own.
func (s *Switchlet) reconnect(why string) {
	s.cfg.Logf("%s; reconnecting to kube-apiserver with the current client certificate", why)
	s.clients.close()
}

// refusedReconnectInterval bounds how often a refused request drops the
// switchlet's connections.
const refusedReconnectInterval = 30 * time.Second

// reconnectIfRefused reconnects when kube-apiserver refused a request with
// 401 Unauthorized although the store holds a certificate that has not
// expired:
// the request may have run over a connection that still presents an
// earlier one. It reconnects at most once per refusedReconnectInterval, so
// that a certificate the cluster refuses for another reason does not drop
// the connections on every request.
func (s *Switchlet) reconnectIfRefused(err error) {
	if !apierrors.IsUnauthorized(err) {
		return
	}
	if _, leaf := s.cfg.Credentials.Current(); Expired(leaf, s.cfg.Now()) {
		return
	}
	s.mu.Lock()
	now := time.Now()
	if !s.refusedReconnect.IsZero() && now.Sub(s.refusedReconnect) < refusedReconnectInterval {
		s.mu.Unlock()
		return
	}
	s.refusedReconnect = now
	s.mu.Unlock()
	s.reconnect("kube-apiserver refused a request although the client certificate is valid")
}

// Username returns the switch identity: the subject of the current client
// certificate, which Credentials checked against the identity it was
// requested for, or Config.Username while there is none.
func (s *Switchlet) Username() string {
	if _, leaf := s.cfg.Credentials.Current(); leaf != nil && leaf.Subject.CommonName != "" {
		return leaf.Subject.CommonName
	}
	return s.cfg.Username
}

// RenewalProblem returns the last rotation error, or nil.
func (s *Switchlet) RenewalProblem() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.renewalProblem
}

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
