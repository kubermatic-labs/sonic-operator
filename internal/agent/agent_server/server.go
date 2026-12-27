// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package agent_server

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"slices"
	"sync/atomic"
	"time"

	pb "github.com/kubermatic-labs/sonic-operator/internal/agent/agentpb"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/ceiling"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/nativeprog"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/txn"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"

	switchAgent "github.com/kubermatic-labs/sonic-operator/internal/agent/interface"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/sonic"

	"github.com/kubermatic-labs/sonic-operator/internal/agent/host"
)

var (
	redisAddr               = flag.String("redis-addr", "127.0.0.1:6379", "The Redis address")
	readOnly                = flag.Bool("read-only", true, "Deprecated: use --write-ceiling=observe-only. Serve only read RPCs and reject all writes, streaming and unknown RPCs. Set to false to enable the write features selected by the --allow-* flags")
	allowAuthoritativeVLANs = flag.Bool("allow-authoritative-vlans", false, "Deprecated: use the write ceiling group authoritative-vlans. Allow authoritative VLAN reconciliation and ownership release when read-only is disabled")
	vlanAuthorityJournalDir = flag.String("vlan-authority-journal-dir", "", "Persistent root-only VLAN authority journal directory; required for authoritative writes")
	allowBreakout           = flag.Bool("allow-breakout", false, "Deprecated: use the write ceiling group breakout. Allow port breakout reconciliation when read-only is disabled")
	breakoutJournalDir      = flag.String("breakout-journal-dir", "", "Private persistent absolute breakout journal directory; required for breakout writes")
	allowNetworkConfig      = flag.Bool("allow-network-config", false, "Deprecated: use the write ceiling group network. Allow network configuration when read-only is disabled")
	allowFRRMigration       = flag.Bool("allow-frr-migration", false, "Deprecated: use the write ceiling group frr-migration. Allow FRR migration when network configuration is enabled and read-only is disabled")
	allowTrafficPolicy      = flag.Bool("allow-traffic-policy", false, "Deprecated: use the write ceiling group traffic-policy. Allow ACL and QoS configuration when network configuration is enabled and read-only is disabled")
	allowRedundancy         = flag.Bool("allow-redundancy", false, "Deprecated: use the write ceiling group redundancy. Allow MLAG and EVPN/VXLAN configuration when network configuration is enabled and read-only is disabled")
	networkJournalDir       = flag.String("network-journal-dir", "", "Private persistent absolute network journal directory; required for network writes and all cooperating writers after first use")
	sonicContainerSocket    = flag.String("sonic-container-socket", "", "Docker Engine API socket of the switch (for example /var/run/docker.sock, mounted into the agent container). Needed by the kinds whose checks run in a SONiC container (StaticRoute, BGP, BGPPeer, DHCPRelay, MLAG, EVPN kinds, Scheduler, buffer kinds). Access to this socket is root on the switch. Unset: those checks are refused")
	hostUnitDir             = flag.String("host-unit-dir", "", "Directory of the host units' input and output files (for example /var/lib/sonic-operator-host-units, mounted into the agent container). Set, the agent runs the switch's programs that its image does not have (sonic-cfggen, python3, chronyd, chronyc, ntpq, the management ip writes) on the host as systemd transient units over the system D-Bus, which management and system settings need. Unset: they are started in the agent's own file system")
	hostUnitHostDir         = flag.String("host-unit-host-dir", "", "The -host-unit-dir directory as the host sees it, when the agent container mounts it elsewhere. Default: the same path")
	writeCeiling            = flag.String("write-ceiling", "", "Local write ceiling, fixed on the switch: \""+ceiling.ObserveOnly+"\" or a comma-separated list of the table groups the agent may write (base, network, traffic-policy, redundancy, frr-migration, authoritative-vlans, breakout, host, artifacts, reboot). The controller cannot raise it. Replaces --read-only and the --allow-* write flags; when those are also given, only what both permit is allowed. Unset: the deprecated flags apply, which default to observe-only")
	allowArtifacts          = flag.Bool("allow-artifacts", false, "Deprecated: use the write ceiling group artifacts. Allow declared site artifacts through the independently installed durable supervisor")
	artifactReservationV1   = flag.Bool("artifact-reservation-v1", false, "Require reciprocal durable artifact publication fencing (compatibility floor)")
)

// legacyWriteFlags are the deprecated flags that --write-ceiling replaces.
var legacyWriteFlags = []string{"read-only", "allow-authoritative-vlans", "allow-breakout", "allow-network-config", "allow-frr-migration", "allow-traffic-policy", "allow-redundancy", "allow-host-config", "allow-artifacts"}

// resolveWriteCeiling returns the effective local write ceiling from the
// parsed command line.
func resolveWriteCeiling(fs *flag.FlagSet) (ceiling.Ceiling, error) {
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	var legacyNames []string
	for _, name := range legacyWriteFlags {
		if set[name] {
			legacyNames = append(legacyNames, "--"+name)
		}
	}
	legacy := ceiling.Legacy{
		ReadOnly: *readOnly, AuthoritativeVLANs: *allowAuthoritativeVLANs, Breakout: *allowBreakout, Network: *allowNetworkConfig,
		FRRMigration: *allowFRRMigration, TrafficPolicy: *allowTrafficPolicy, Redundancy: *allowRedundancy, Host: *allowHostConfig, Artifacts: *allowArtifacts,
	}
	c, warning, err := ceiling.Resolve(*writeCeiling, set["write-ceiling"], legacy, len(legacyNames) > 0)
	if err != nil {
		return ceiling.Ceiling{}, fmt.Errorf("--write-ceiling: %w", err)
	}
	if len(legacyNames) > 0 {
		log.Printf("WARNING: %v are deprecated; set --write-ceiling=%s instead", legacyNames, ceiling.FromLegacy(legacy))
	}
	if warning != "" {
		log.Printf("WARNING: %s", warning)
	}
	return c, nil
}

// AdmitNetworkWrite checks one network write against the local write ceiling
// before anything is written. Its kind is checked before its spec is parsed.
func AdmitNetworkWrite(c ceiling.Ceiling, r *pb.NetworkRequest) error {
	if !c.Allows(ceiling.Network) || c.ObserveOnly() {
		return callError(CodePermissionDenied, "network configuration requires the network group in the local write ceiling (deprecated: --allow-network-config=true and --read-only=false)")
	}
	if r == nil {
		return callError(CodeInvalidArgument, "network request required")
	}
	if err := networkKindGate(r.GetKind(), c); err != nil {
		return err
	}
	return vlanGate(r.GetKind() == kindVLAN, c)
}

// AdmitSwitchConfig checks a generation against the local write ceiling
// before anything is written. A generation is admitted only if every entry
// would be admitted on its own; otherwise nothing is applied.
func AdmitSwitchConfig(c ceiling.Ceiling, r *pb.ApplySwitchConfigRequest) error {
	if !c.Allows(ceiling.Network) || c.ObserveOnly() {
		return callError(CodePermissionDenied, "SwitchConfig delivery requires the network group in the local write ceiling (deprecated: --allow-network-config=true and --read-only=false)")
	}
	if r == nil {
		return callError(CodeInvalidArgument, "switch config request required")
	}
	for _, entry := range r.GetEntries() {
		if entry.GetNetwork() == nil {
			return callError(CodeInvalidArgument, "network request required in every entry")
		}
		if err := networkKindGate(entry.GetNetwork().GetKind(), c); err != nil {
			return err
		}
	}
	if err := vlanGate(writesVLAN(r), c); err != nil {
		return err
	}
	if writesHost(r) && !c.Allows(ceiling.Host) {
		return callError(CodePermissionDenied, fmt.Sprintf("management and system configuration is outside the local write ceiling (%s): requires group %s", c, ceiling.Host))
	}
	return nil
}

// vlanGate checks a write with VLANs against the ceiling.
func vlanGate(writes bool, c ceiling.Ceiling) error {
	if writes && !c.AllowsNetworkKind(kindVLAN) {
		return callError(CodePermissionDenied, fmt.Sprintf("VLANs are outside the local write ceiling (%s): requires groups %s and %s", c, ceiling.Base, ceiling.Network))
	}
	return nil
}

// networkKindGate applies the per-kind groups of the ceiling to one network write.
// Noncanonical kinds are rejected by ValidateNetworkRequest before any
// backend dispatch.
func networkKindGate(kind string, c ceiling.Ceiling) error {
	if kind == "FRRMigration" && !c.Allows(ceiling.FRRMigration) {
		return callError(CodePermissionDenied, "FRR migration requires the frr-migration group in the local write ceiling (deprecated: --allow-frr-migration=true)")
	}
	switch kind {
	case "MLAG", "VXLANTunnel", "VLANVNI", "EVPNPeer", "EVPN":
		if !c.Allows(ceiling.Redundancy) {
			return callError(CodePermissionDenied, "redundancy requires the redundancy group in the local write ceiling (deprecated: --allow-redundancy=true)")
		}
	case "BufferPool", "BufferProfile", "BufferPG", "BufferQueue", "ACLPolicy", "ACLBinding", "QoSMap", "Scheduler", "QoSBinding":
		if !c.Allows(ceiling.TrafficPolicy) {
			return callError(CodePermissionDenied, "traffic policy requires the traffic-policy group in the local write ceiling (deprecated: --allow-traffic-policy=true)")
		}
	}
	return nil
}

// kindVLAN is the network kind of a VLAN in a SwitchConfig generation.
const kindVLAN = "VLAN"

// writesVLAN reports whether a generation contains a VLAN.
func writesVLAN(r *pb.ApplySwitchConfigRequest) bool {
	return slices.ContainsFunc(r.GetEntries(), func(e *pb.SwitchConfigEntry) bool { return e.GetNetwork().GetKind() == kindVLAN })
}

// proxyServer applies and reads the switch's configuration for the
// switchlet and, through a Frontend, for the gRPC server.
type proxyServer struct {
	SwitchAgent switchAgent.SwitchAgent
	// transactions, when set, applies SwitchConfig generations through the
	// transaction engine (--switchconfig-transactions).
	transactions *txn.Engine
	// ownership, when set, keeps the claims of the last applied generation
	// and deletes dropped claims (--switchconfig-ownership-file).
	ownership *ownershipStore
	// writes is the local write ceiling; it bounds deletes as well.
	writes ceiling.Ceiling
	// inflight is the request of the transaction awaiting confirmation.
	inflight inflightSwitchConfig
	// baselines is the runtime state before that transaction.
	baselines runtimeBaselines
	// tooSlow counts consecutive applies of one generation that ran out
	// their apply time by their own work (switchConfigTooSlow).
	tooSlow tooSlowCounter
	// hostEngine returns the host engine that applies Management and
	// System entries; it is set once at start-up and unset without
	// --host-journal-dir.
	hostEngine atomic.Pointer[func(context.Context) (*host.Engine, error)]
	// verifyWait bounds how long a generation may take to converge.
	verifyWait time.Duration
	// switchlet: generations come from kube-apiserver through the
	// switchlet; the gRPC ApplySwitchConfig is refused (--switchlet).
	switchlet bool
}

// Server is the agent's apply and read path as a Frontend sees it.
type Server = proxyServer

// NewProxyServer returns a Server backed by the given SwitchAgent.
func NewProxyServer(switchAgentImpl switchAgent.SwitchAgent) *Server {
	return &proxyServer{SwitchAgent: switchAgentImpl}
}

func (s *proxyServer) GetDeviceInfo(ctx context.Context, request *pb.GetDeviceInfoRequest) (*pb.GetDeviceInfoResponse, error) {
	log.Printf("GetDeviceInfo called")

	// Fetch device info from the SwitchAgent
	device, status := s.SwitchAgent.GetDeviceInfo(ctx)
	if status != nil {
		return &pb.GetDeviceInfoResponse{
			Status: &pb.Status{
				Code:    status.Code,
				Message: status.Message,
			},
		}, nil
	}

	if device == nil {
		return nil, callError(CodeInternal, "backend returned no device information")
	}
	return &pb.GetDeviceInfoResponse{
		Status: &pb.Status{
			Code:    0,
			Message: "Success",
		},
		LocalMacAddress: device.LocalMacAddress,
		Hwsku:           device.Hwsku,
		SonicOsVersion:  device.SonicOSVersion,
		AsicType:        device.AsicType,
		Readiness:       device.Readiness,
		PushDelivery:    !s.switchlet,
	}, nil
}

func (s *proxyServer) ListInterfaces(ctx context.Context, request *pb.ListInterfacesRequest) (*pb.ListInterfacesResponse, error) {
	log.Printf("ListInterfaces called")

	interfaceList, status := s.SwitchAgent.ListInterfaces(ctx)
	if status != nil {
		return &pb.ListInterfacesResponse{
			Status: &pb.Status{
				Code:    status.Code,
				Message: fmt.Sprintf("failed to list interfaces: %v", status.Message),
			},
		}, nil
	}

	if interfaceList == nil {
		return nil, callError(CodeInternal, "backend returned no interface list")
	}
	var interfaces = make([]*pb.Interface, 0, len(interfaceList.Items))
	for _, iface := range interfaceList.Items {
		interfaces = append(interfaces, &pb.Interface{
			Name:              iface.Name,
			NativeName:        iface.NativeName,
			AliasName:         iface.AliasName,
			MacAddress:        iface.MacAddress,
			OperationalStatus: string(iface.OperationStatus),
			AdminStatus:       string(iface.AdminStatus),
		})
	}

	return &pb.ListInterfacesResponse{
		Status: &pb.Status{
			Code:    0,
			Message: "Success",
		},
		Interfaces: interfaces,
	}, nil
}

func (s *proxyServer) ListPorts(ctx context.Context, request *pb.ListPortsRequest) (*pb.ListPortsResponse, error) {
	log.Printf("ListPorts called")

	portList, status := s.SwitchAgent.ListPorts(ctx)
	if status != nil {
		return &pb.ListPortsResponse{
			Status: &pb.Status{
				Code:    status.Code,
				Message: fmt.Sprintf("failed to list ports: %v", status.Message),
			},
		}, nil
	}

	if portList == nil {
		return nil, callError(CodeInternal, "backend returned no port list")
	}
	var ports = make([]*pb.Port, 0, len(portList.Items))
	for _, port := range portList.Items {
		ports = append(ports, &pb.Port{
			Name:  port.Name,
			Alias: port.Alias,
		})
	}

	return &pb.ListPortsResponse{
		Status: &pb.Status{
			Code:    0,
			Message: "Success",
		},
		Ports: ports,
	}, nil
}

func (s *proxyServer) GetInterface(ctx context.Context, request *pb.GetInterfaceRequest) (*pb.GetInterfaceResponse, error) {
	log.Printf("GetInterface called: interface=%s", request.GetInterfaceName())

	iface, status := s.SwitchAgent.GetInterface(ctx, &agent.Interface{
		TypeMeta: agent.TypeMeta{
			Kind: agent.InterfaceKind,
		},
		Name: request.GetInterfaceName(),
	})
	if status != nil {
		return &pb.GetInterfaceResponse{
			Status: &pb.Status{
				Code:    status.Code,
				Message: fmt.Sprintf("failed to get interface: %v", status.Message),
			},
		}, nil
	}

	if iface == nil {
		return nil, callError(CodeInternal, "backend returned no interface")
	}
	return &pb.GetInterfaceResponse{
		Status: &pb.Status{
			Code:    0,
			Message: "Success",
		},
		Interface: &pb.Interface{
			Name:              iface.Name,
			NativeName:        iface.NativeName,
			AliasName:         iface.AliasName,
			MacAddress:        iface.MacAddress,
			OperationalStatus: string(iface.OperationStatus),
			AdminStatus:       string(iface.AdminStatus),
		},
	}, nil
}

func (s *proxyServer) GetInterfaceNeighbor(ctx context.Context, request *pb.GetInterfaceNeighborRequest) (*pb.GetInterfaceNeighborResponse, error) {
	log.Printf("GetInterfaceNeighbor called: interface=%s", request.GetInterfaceName())

	ifaceNeighbor, status := s.SwitchAgent.GetInterfaceNeighbor(ctx, &agent.Interface{
		TypeMeta: agent.TypeMeta{
			Kind: agent.InterfaceKind,
		},
		Name: request.GetInterfaceName(),
	})
	if status != nil {
		return &pb.GetInterfaceNeighborResponse{
			Status: &pb.Status{
				Code:    status.Code,
				Message: fmt.Sprintf("failed to get interface neighbor: %v", status.Message),
			},
		}, nil
	}

	if ifaceNeighbor == nil {
		return nil, callError(CodeInternal, "backend returned no interface neighbor")
	}
	return &pb.GetInterfaceNeighborResponse{
		Status: &pb.Status{
			Code:    0,
			Message: "Success",
		},
		Interface: request.GetInterfaceName(),
		Neighbor: &pb.InterfaceNeighbor{
			MacAddress:            ifaceNeighbor.MacAddress,
			NeighborInterfaceName: ifaceNeighbor.Handle,
			SystemName:            ifaceNeighbor.SystemName,
		},
	}, nil
}

// Frontend serves the agent's handlers to other machines. The gRPC server of
// push delivery is the only one; a switchlet runs without.
type Frontend interface {
	// Register takes the handlers. It is called once, before Serve.
	Register(server *Server, hosts *HostEngines)
	// Serve listens and serves until the frontend stops. It ends the
	// process when that fails.
	Serve()
	Stop()
}

// OpenFrontend validates the frontend's configuration and prepares it, before
// the agent contacts the switch. It ends the process when the configuration
// is invalid, and returns nil when the agent serves nothing (a switchlet
// without a server certificate).
type OpenFrontend func(writes ceiling.Ceiling, switchletMode bool) Frontend

// requireJournalDirs ends the process when a permitted write has no journal.
func requireJournalDirs(writes ceiling.Ceiling) {
	if writes.Allows(ceiling.AuthoritativeVLANs) && *vlanAuthorityJournalDir == "" {
		log.Fatal("--vlan-authority-journal-dir is required when authoritative VLANs are enabled")
	}
	if writes.Allows(ceiling.Breakout) && *breakoutJournalDir == "" {
		log.Fatal("--breakout-journal-dir is required when breakout writes are enabled")
	}
	if writes.Allows(ceiling.Network) && *networkJournalDir == "" {
		log.Fatal("--network-journal-dir is required when network writes are enabled")
	}
}

// StartServer runs the agent. It returns only when the frontend stops.
func StartServer(open OpenFrontend) {
	flag.Parse()
	writes, err := resolveWriteCeiling(flag.CommandLine)
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("local write ceiling: %s", writes)
	if writes.Allows(ceiling.Artifacts) && (!*artifactReservationV1 || *vlanAuthorityJournalDir == "" || *breakoutJournalDir == "" || *networkJournalDir == "") {
		log.Fatal("artifact writes require reservation-v1 and all cooperating journals")
	}

	if *switchletMode && !*switchConfigTransactions {
		log.Fatal("--switchlet requires --switchconfig-transactions: every generation from kube-apiserver is applied through the transaction engine")
	}
	frontend := open(writes, *switchletMode)
	if frontend != nil {
		defer frontend.Stop()
	}
	requireJournalDirs(writes)

	swAgent, err := sonic.NewSonicRedisAgent(*redisAddr)
	if err != nil {
		log.Fatalf("failed to create SonicRedisAgent: %v", err)
	}
	if err := swAgent.SetContainerAccess(context.Background(), *sonicContainerSocket); err != nil {
		log.Fatalf("invalid SONiC container access: %v", err)
	}
	sonic.LogContainerAccess(swAgent.ContainerAccess())
	units, err := hostUnitDirs(*hostUnitDir, *hostUnitHostDir)
	if err != nil {
		log.Fatal(hostUnitsFailure(err, *hostJournalDir, host.CheckPending))
	}
	if units != nil {
		if err := swAgent.SetHostUnits(*units); err != nil {
			log.Fatal(hostUnitsFailure(err, *hostJournalDir, host.CheckPending))
		}
	}
	sonic.LogHostUnits(units)
	if err := configureVLANAuthorityJournal(swAgent, *vlanAuthorityJournalDir, writes.Allows(ceiling.AuthoritativeVLANs), writes.ObserveOnly()); err != nil {
		log.Fatalf("invalid VLAN authority journal configuration: %v", err)
	}
	if err := configureBreakoutJournal(swAgent, *breakoutJournalDir, writes.Allows(ceiling.Breakout), writes.ObserveOnly()); err != nil {
		log.Fatalf("invalid breakout journal configuration: %v", err)
	}
	if err := configureNetworkJournal(swAgent, *networkJournalDir, writes.Allows(ceiling.Network), writes.ObserveOnly()); err != nil {
		log.Fatalf("invalid network journal configuration: %v", err)
	}
	startBreakoutRecovery(swAgent, *breakoutJournalDir, writes)

	server := &proxyServer{SwitchAgent: swAgent, writes: writes, switchlet: *switchletMode}
	confirmer, confirm := newSwitchletConfirmerFor(*switchletMode)
	if err := configureTransactions(context.Background(), swAgent, server, transactionOptions{Enabled: *switchConfigTransactions, Dir: *transactionJournalDir, Deadline: *transactionDeadline, ConfirmSettle: *transactionConfirmSettle, AllowWithoutWatchdog: *allowTransactionsWithoutWatchdog, WatchdogConfig: readInstalledRecoveryConfig, Confirm: confirm, Reachable: confirmer.reachability(), HostGroups: *hostJournalDir != ""}); err != nil {
		log.Fatalf("invalid transaction engine configuration: %v", err)
	}
	if err := configureOwnership(context.Background(), server, *switchConfigOwnershipFile, *switchConfigTransactions); err != nil {
		log.Fatalf("invalid ownership configuration: %v", err)
	}
	hosts, err := openHostEngines(swAgent, writes.Allows(ceiling.Host))
	if err != nil {
		log.Fatal("host recovery initialization failed")
	}
	if *hostJournalDir != "" {
		resolve := hosts.Engine
		server.hostEngine.Store(&resolve)
	}
	if frontend != nil {
		frontend.Register(server, hosts)
	}

	if *switchletMode {
		runSwitchlet(server, writes, confirmer, frontend != nil)
	}
	if frontend == nil {
		log.Fatal("the agent has neither a gRPC server nor --switchlet: nothing would deliver its configuration")
	}
	frontend.Serve()
}

// startBreakoutRecovery starts recoverBreakout when the agent may write
// breakouts and has a breakout journal.
func startBreakoutRecovery(a *sonic.SonicAgent, journalDir string, writes ceiling.Ceiling) {
	if journalDir != "" && writes.Allows(ceiling.Breakout) && !writes.ObserveOnly() {
		go recoverBreakout(a)
	}
}

// recoverBreakout rolls back a breakout transition the agent did not confirm
// before it stopped. It retries, with backoff and without a cap, while the
// journals, a SwitchConfig transaction or the switch hold it back: every
// write stays frozen until the rollback finishes, so giving up would leave
// the switch stuck until the next agent restart.
func recoverBreakout(a *sonic.SonicAgent) {
	retryBreakoutRecovery(context.Background(), a.RecoverBreakout, txn.Backoff)
}

// breakoutRecoveryBackoff returns the wait before retry attempt (from 1):
// 10 s, doubling up to 5 min.
func breakoutRecoveryBackoff(attempt int) time.Duration {
	d := 10 * time.Second
	for i := 1; i < attempt && d < 5*time.Minute; i++ {
		d *= 2
	}
	return min(d, 5*time.Minute)
}

func retryBreakoutRecovery(ctx context.Context, recover func(context.Context) (bool, error), backoff func(context.Context, time.Duration) error) {
	for attempt := 1; ctx.Err() == nil; attempt++ {
		rolledBack, err := recover(ctx)
		if err == nil {
			if rolledBack {
				log.Printf("breakout recovery: an unconfirmed breakout was rolled back; the previous layout is restored")
			}
			return
		}
		wait := breakoutRecoveryBackoff(attempt)
		log.Printf("breakout recovery: an unconfirmed breakout is not rolled back yet (attempt %d, next in %s): %v", attempt, wait, err)
		if backoff(ctx, wait) != nil {
			return
		}
	}
}

// hostUnitsFailure is the fatal message for host units the agent refuses at
// start (a host unit directory that is not the agent's own). The agent then
// stops before it recovers its host journal. A host transaction pending there
// is still rolled back at its deadline by the host recovery watchdog
// (sonic-operator-host-recovery.timer), which runs without the agent; only
// without the watchdog does it stay pending until the directory is fixed and
// the agent restarts. The message says so and names the journal. pending is
// host.CheckPending. Its ErrConflict can also mean that the record changed
// while it was read, so a conflict is checked a second time: only two
// conflicts in a row are reported as pending.
func hostUnitsFailure(err error, hostJournal string, pending func(string) error) string {
	msg := fmt.Sprintf("invalid host units: %v", err)
	if hostJournal == "" {
		return msg
	}
	const recovery = "the host recovery watchdog (sonic-operator-host-recovery.timer) rolls it back at its deadline even though the agent does not start; if the watchdog is not running it stays pending until the host unit directory is fixed and the agent restarts"
	perr := pending(hostJournal)
	switch {
	case perr == nil:
		return msg
	case errors.Is(perr, host.ErrConflict):
		state := "is pending"
		if again := pending(hostJournal); !errors.Is(again, host.ErrConflict) {
			state = "is or was just pending"
		}
		return msg + fmt.Sprintf("; a host transaction %s in the host journal %s: %s", state, hostJournal, recovery)
	default:
		return msg + fmt.Sprintf("; whether a host transaction is pending in the host journal %s is unknown (%v); if one is, %s", hostJournal, perr, recovery)
	}
}

// hostUnitDirs returns the host unit directory of the flags; nil when
// -host-unit-dir is unset.
func hostUnitDirs(dir, hostDir string) (*nativeprog.HostDir, error) {
	if dir == "" {
		if hostDir != "" {
			return nil, fmt.Errorf("-host-unit-host-dir needs -host-unit-dir")
		}
		return nil, nil
	}
	if hostDir == "" {
		hostDir = dir
	}
	return &nativeprog.HostDir{Container: dir, Host: hostDir}, nil
}
