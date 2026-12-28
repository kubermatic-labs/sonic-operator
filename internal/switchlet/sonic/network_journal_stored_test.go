// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"os"
	"path/filepath"
	"testing"
)

// storedNetworkJournal was written by a switchlet from before the gRPC server
// was separated from the apply path. Switches in the field hold such
// journals: it must stay readable and be written the same way. Do not
// regenerate it to make a test pass.
const storedNetworkJournal = `{"checksum":"c5bbf074ca192e41d74a48abd61d808f61dd87c93ca8e37c3fbf7d448f5c5aec","version":1,"records":{"PortChannel|PortChannel1":{"kind":"PortChannel","owner_id":"push-uid-1","fields":null,"owned":null,"fingerprint":"","pending":{"request":{"kind":"PortChannel","ownerID":"push-uid-1","spec":{"name":"PortChannel1","members":["Ethernet4"],"adminState":"up","mtu":9100}},"activation":"Prepared","before":{"PORTCHANNEL|PortChannel1":{}},"after":{"PORTCHANNEL_MEMBER|PortChannel1|Ethernet4":{"NULL":"NULL"},"PORTCHANNEL|PortChannel1":{"admin_status":"up","mtu":"9100"}},"owned":{"PORTCHANNEL_MEMBER|PortChannel1|Ethernet4":{"NULL":"NULL"},"PORTCHANNEL|PortChannel1":{"admin_status":"up","mtu":"9100"}},"pre_hash":"a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1","post_hash":"a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1"}},"VLAN|10":{"kind":"VLAN","owner_id":"switchlet:VLAN/10","fields":{"VLAN_MEMBER|Vlan10|Ethernet0":{"tagging_mode":"tagged"},"VLAN|Vlan10":{"vlanid":"10"}},"owned":{"VLAN_MEMBER|Vlan10|Ethernet0":{"tagging_mode":"tagged"},"VLAN|Vlan10":{"vlanid":"10"}},"fingerprint":"a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1","deletion_policy":"Delete"},"VRF|Vrf-red":{"kind":"VRF","owner_id":"switchlet:VRF/Vrf-red","fields":{"VRF|Vrf-red":{"NULL":"NULL"}},"owned":{"VRF|Vrf-red":{"NULL":"NULL"}},"fingerprint":"a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1"}}}`

func TestStoredNetworkJournalStaysReadable(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "network.json")
	if err := os.WriteFile(path, []byte(storedNetworkJournal), 0o600); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	j := &vlanAuthorityJournal{root: root}
	state, err := loadNetworkJournal(j)
	if err != nil {
		t.Fatal(err)
	}
	if vlan := state.Records["VLAN|10"]; vlan == nil || vlan.DeletionPolicy != networkVLANDeletionDelete || vlan.OwnerID != "switchlet:VLAN/10" {
		t.Fatalf("VLAN record: %+v", vlan)
	}
	lag := state.Records["PortChannel|PortChannel1"]
	if lag == nil || lag.Pending == nil || lag.Pending.Request.OwnerID != "push-uid-1" || len(lag.Pending.Request.Spec) == 0 {
		t.Fatalf("pending record: %+v", lag)
	}
	if err := writeNetworkJournal(j, state); err != nil {
		t.Fatal(err)
	}
	written, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(written) != storedNetworkJournal {
		t.Fatalf("the journal is written differently:\n%s", written)
	}
}
