// SPDX-License-Identifier: Apache-2.0

package server

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/ceiling"
	swerrors "github.com/kubermatic-labs/sonic-operator/internal/switchlet/errors"
	switchbackend "github.com/kubermatic-labs/sonic-operator/internal/switchlet/interface"
	pb "github.com/kubermatic-labs/sonic-operator/internal/switchlet/switchletpb"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn"
	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
)

// The files below were written by a switchlet from before the gRPC server was
// separated from the apply path. Switches in the field hold such files, so
// they must stay readable and keep their meaning. Do not regenerate them to
// make a test pass.

// storedRequest is the request the stored journals were written for.
func storedRequest() *pb.ApplySwitchConfigRequest {
	return &pb.ApplySwitchConfigRequest{
		SwitchConfigUid: "8d6f0d1e-0c5e-4f0e-9a51-0d5a8c1f7b11", Generation: 7,
		Entries: []*pb.SwitchConfigEntry{
			{Source: "VRF/Vrf-red", Network: &pb.NetworkRequest{Kind: "VRF", OwnerId: "switchlet:VRF/Vrf-red", SpecJson: []byte(`{"name":"Vrf-red"}`)}},
			{Source: "VLAN/10", Network: &pb.NetworkRequest{Kind: "VLAN", OwnerId: "switchlet:VLAN/10", SpecJson: []byte(`{"id":10,"members":[{"interfaceName":"Ethernet0","taggingMode":"tagged"}]}`)}},
		},
		Ownership: &pb.SwitchConfigOwnership{
			Claims:              []string{"VLAN/switchlet:VLAN/10", "VRF/switchlet:VRF/Vrf-red", "MLAG/*"},
			Observed:            []*pb.SwitchConfigObservedTable{{Table: "BGP_NEIGHBOR"}, {Table: "PORT", Keys: []string{"Ethernet4", "Ethernet8"}}},
			Shared:              []*pb.SwitchConfigSharedKey{{Table: "DEVICE_METADATA", Key: "localhost", Fields: []string{"bgp_asn"}}},
			ConfirmedGeneration: 6,
		},
		RequireTransaction: true,
	}
}

const (
	storedTransactionID      = "341240e976d52ea1270a5544b0c5f1cb"
	storedTransactionJournal = `{"version":1,"checksum":"258af43d01ffda42808a0a5e5037561eca59a4dec06be21506cbddd7b2aae78d","entry":{"id":"341240e976d52ea1270a5544b0c5f1cb","generation":{"uid":"8d6f0d1e-0c5e-4f0e-9a51-0d5a8c1f7b11","number":7,"digest":"bf6fdffce774dc9aacddcf9b8e3b3be5f62f92cc8fba6b09d2fa1ab214b3733f"},"groups":["network"],"snapshots":[{"group":"network","file":"snapshot-341240e976d52ea1270a5544b0c5f1cb-network.json","sha256":"346d0d0f76ed5f699d6d7252dd4433a9d1a8665eebcb754ff23afd54e348bf82","size":30}],"phase":"Verified","connection":"c1","created":"2026-12-27T19:21:54.981212626Z","bootID":"boot","deadlineUptime":70,"verifiedUptime":10}}`
	storedSnapshot           = `{"switchlet:VRF/Vrf-old":true}`
	storedLatchedJournal     = `{"version":1,"checksum":"9ae36fac2dbc940df767c4f50af1d161f597b5222c209fca1bb28ea913a077e6","failed":{"generation":{"uid":"8d6f0d1e-0c5e-4f0e-9a51-0d5a8c1f7b11","number":7,"digest":"ae2360cf6dcbfe5b3d5d8a2d2339b69e09cda93de57b7ab64dea4f012cdc0bf7"},"reason":"apply failed: VRF/Vrf-red refused: the switchlet cannot check observed keys (and 1 more entries failed)"}}`
	storedOwnershipRecord    = `{"version":1,"switchConfigUID":"8d6f0d1e-0c5e-4f0e-9a51-0d5a8c1f7b11","generation":7,"claims":["VLAN/switchlet:VLAN/10","VRF/switchlet:VRF/Vrf-red"]}`
)

// The digest in the transaction journal is the SHA-256 of the request's
// deterministic protobuf encoding. A switchlet must compute the digest an
// earlier version stored for the same request.
func TestStoredSwitchConfigDigest(t *testing.T) {
	digest, err := switchConfigDigest(storedRequest())
	if err != nil || digest != "ae2360cf6dcbfe5b3d5d8a2d2339b69e09cda93de57b7ab64dea4f012cdc0bf7" {
		t.Fatalf("digest %s, %v", digest, err)
	}
	request := storedRequest()
	request.Ownership.Observed, request.Ownership.Shared = nil, nil
	digest, err = switchConfigDigest(request)
	if err != nil || digest != "bf6fdffce774dc9aacddcf9b8e3b3be5f62f92cc8fba6b09d2fa1ab214b3733f" {
		t.Fatalf("digest without observed and shared keys %s, %v", digest, err)
	}
}

// openStored opens a transaction engine over a stored journal.
func openStored(t *testing.T, files map[string]string) (*proxyServer, *txBackend) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "txn")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	b := &txBackend{applied: map[string]bool{"switchlet:VRF/Vrf-red": true, "switchlet:VLAN/10": true}, saved: map[string]bool{}}
	e, err := txn.Open(dir, []txn.Group{txGroup{b}}, txn.Options{Clock: &txClock{sec: 20}, Logf: t.Logf, ConfirmSettle: -1})
	if err != nil {
		t.Fatal(err)
	}
	return &proxyServer{SwitchBackend: b, transactions: e}, b
}

// A transaction that an earlier version left in flight is rolled back to its
// snapshot by the version that replaces it.
func TestStoredTransactionIsRolledBack(t *testing.T) {
	s, b := openStored(t, map[string]string{
		txn.JournalFile: storedTransactionJournal,
		"snapshot-" + storedTransactionID + "-network.json": storedSnapshot,
	})
	if err := s.transactions.Recover(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(b.applied) != 1 || !b.applied["switchlet:VRF/Vrf-old"] {
		t.Fatalf("restored %v", b.applied)
	}
	if st, err := s.transactions.Status(t.Context()); err != nil || st.Entry != nil {
		t.Fatalf("status %+v, %v", st, err)
	}
}

// A generation that an earlier version latched stays latched.
func TestStoredLatchHolds(t *testing.T) {
	s, b := openStored(t, map[string]string{txn.JournalFile: storedLatchedJournal})
	if err := s.transactions.Recover(t.Context()); err != nil {
		t.Fatal(err)
	}
	out, err := s.ApplySwitchConfig(onConnection(t.Context(), "c1"), storedRequest())
	if err != nil || out.GetStatus().GetCode() != swerrors.ROLLED_BACK || len(b.ensured) != 0 {
		t.Fatalf("latched generation: %+v, %v, ensured %v", out.GetStatus(), err, b.ensured)
	}
}

func TestStoredOwnershipRecordStaysReadable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ownership.json")
	if err := os.WriteFile(path, []byte(storedOwnershipRecord), 0o600); err != nil {
		t.Fatal(err)
	}
	store := &ownershipStore{path: path}
	record, err := store.load()
	if err != nil || record == nil || record.Generation != 7 || len(record.Claims) != 2 {
		t.Fatalf("record %+v, %v", record, err)
	}
	if err := store.save(record); err != nil {
		t.Fatal(err)
	}
	if written, err := os.ReadFile(path); err != nil || string(written) != storedOwnershipRecord {
		t.Fatalf("the record is written differently: %s, %v", written, err)
	}
}

// readBackend answers the reads that SwitchCommand serves.
type readBackend struct{ switchbackend.SwitchBackend }

func (readBackend) GetDeviceInfo(context.Context) (*swtypes.SwitchDevice, *swtypes.Status) {
	return &swtypes.SwitchDevice{Hwsku: "Force10-S6000", SonicOSVersion: "202511", LocalMacAddress: "aa:bb:cc:00:00:01", AsicType: "vs", Readiness: 1}, nil
}

func (readBackend) ListPorts(context.Context) (*swtypes.PortList, *swtypes.Status) {
	return &swtypes.PortList{Items: []swtypes.Port{{Name: "Ethernet0", Alias: "fortyGigE0/0"}}}, nil
}

func (readBackend) GetInterface(context.Context, *swtypes.Interface) (*swtypes.Interface, *swtypes.Status) {
	return &swtypes.Interface{Name: "eth0-0", NativeName: "Ethernet0", AdminStatus: swtypes.StatusUp, OperationStatus: swtypes.StatusDown}, nil
}

func (readBackend) GetInterfaceNeighbor(context.Context, *swtypes.Interface) (*swtypes.InterfaceNeighbor, *swtypes.Status) {
	return &swtypes.InterfaceNeighbor{MacAddress: "aa:bb:cc:00:00:02", Handle: "Ethernet4", SystemName: "leaf-2"}, nil
}

// The output of a SwitchCommand is stored in its status and read by scripts.
func TestSwitchCommandOutputFormat(t *testing.T) {
	c := newSwitchletCommander(&proxyServer{SwitchBackend: readBackend{}}, ceiling.Ceiling{})
	for _, tt := range []struct {
		request api.SwitchCommandRequest
		want    string
	}{
		{api.SwitchCommandRequest{ID: "1", Command: api.SwitchCommandShowVersion}, `{"status":{"message":"Success"},"hwsku":"Force10-S6000","localMacAddress":"aa:bb:cc:00:00:01","sonicOsVersion":"202511","asicType":"vs","readiness":1}`},
		{api.SwitchCommandRequest{ID: "2", Command: api.SwitchCommandShowPorts}, `{"status":{"message":"Success"},"ports":[{"name":"Ethernet0","alias":"fortyGigE0/0"}]}`},
		{api.SwitchCommandRequest{ID: "3", Command: api.SwitchCommandShowInterface, Interface: "Ethernet0"}, `{"status":{"message":"Success"},"interface":{"name":"eth0-0","nativeName":"Ethernet0","operationalStatus":"down","adminStatus":"up"}}{"status":{"message":"Success"},"interface":"Ethernet0","neighbor":{"neighborInterfaceName":"Ethernet4","macAddress":"aa:bb:cc:00:00:02","systemName":"leaf-2"}}`},
	} {
		var out bytes.Buffer
		if err := c.Run(t.Context(), tt.request, &out); err != nil {
			t.Fatal(err)
		}
		var got bytes.Buffer
		for d := json.NewDecoder(&out); d.More(); {
			var m json.RawMessage
			if err := d.Decode(&m); err != nil {
				t.Fatal(err)
			}
			if err := json.Compact(&got, m); err != nil {
				t.Fatal(err)
			}
		}
		if got.String() != tt.want {
			t.Errorf("%s:\n got %s\nwant %s", tt.request.Command, got.String(), tt.want)
		}
	}
}

// The message of a delivery that fails before anything is applied reaches
// the SwitchConfig's Configured condition as it is.
func TestSwitchletRefusalMessages(t *testing.T) {
	d := &swtypes.SwitchConfigDelivery{SwitchConfigUID: "uid", Generation: 1, RequireTransaction: true}
	entry := func(kind string) swtypes.SwitchConfigEntry {
		return swtypes.SwitchConfigEntry{Source: kind + "/x", Network: &swtypes.NetworkRequest{Kind: kind, OwnerID: "switchlet:" + kind + "/x", Spec: []byte(`{}`)}}
	}
	for _, tt := range []struct{ writes, kind, want string }{
		{"observe-only", "VRF", "rpc error: code = PermissionDenied desc = SwitchConfig delivery requires the network group in the local write ceiling (deprecated: --allow-network-config=true and --read-only=false)"},
		{"reboot", "VRF", "rpc error: code = PermissionDenied desc = SwitchConfig delivery requires the network group in the local write ceiling (deprecated: --allow-network-config=true and --read-only=false)"},
		{"network", "ACLPolicy", "rpc error: code = PermissionDenied desc = traffic policy requires the traffic-policy group in the local write ceiling (deprecated: --allow-traffic-policy=true)"},
		{"network", "MLAG", "rpc error: code = PermissionDenied desc = redundancy requires the redundancy group in the local write ceiling (deprecated: --allow-redundancy=true)"},
		{"network", "VLAN", "rpc error: code = PermissionDenied desc = VLANs are outside the local write ceiling (network): requires groups base and network"},
		{"network", "System", "rpc error: code = PermissionDenied desc = management and system configuration is outside the local write ceiling (network): requires group host"},
	} {
		writes, err := ceiling.Parse(tt.writes)
		if err != nil {
			t.Fatal(err)
		}
		s, b, _ := txServer(t)
		request := *d
		request.Entries = []swtypes.SwitchConfigEntry{entry(tt.kind)}
		_, err = newSwitchletApplier(s, writes).ApplySwitchConfig(t.Context(), &request)
		if err == nil || err.Error() != tt.want || len(b.ensured) != 0 {
			t.Errorf("%s under %s:\n got %v\nwant %s", tt.kind, tt.writes, err, tt.want)
		}
	}
}
