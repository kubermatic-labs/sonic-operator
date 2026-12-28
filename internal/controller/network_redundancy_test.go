// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"encoding/json"
	"reflect"
	"testing"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

var redundancyTestSpecs = []struct{ kind, spec, target string }{
	{"MLAG", `{"domainID":1,"peerSwitchRef":{"name":"peer"},"localAddress":"192.0.2.1","peerAddress":"192.0.2.2","peerLink":"PortChannel10","members":["PortChannel20"]}`, "1"},
	{"VXLANTunnel", `{"name":"vtep","sourceAddress":"192.0.2.1","evpnNVO":"nvo"}`, "vtep"},
	{"VLANVNI", `{"tunnel":"vtep","vlanID":10,"vni":10010,"routeDistinguisher":"65000:10","importRouteTargets":["65000:10"],"exportRouteTargets":["65000:10"]}`, "vtep|10"},
	{"EVPNPeer", `{"address":"2001:0db8::2","remoteASN":65002,"localAddress":"2001:db8::1"}`, "default|2001:db8::2"},
	{"EVPN", `{"tunnel":"vtep","adminState":"Down"}`, "default"},
}

var redundancyInvalidFields = map[string][]string{
	"EVPN":        {`{"tunnel":"bad|tunnel"}`, `{"adminState":"Up"}`, `{"adminState":"invalid"}`, `{"mappingRefs":[{"name":"a"},{"name":"a"}]}`},
	"MLAG":        {`{"domainID":0}`, `{"domainID":4096}`, `{"peerSwitchRef":{"name":"leaf"}}`, `{"localAddress":"2001:db8::1"}`, `{"peerAddress":"192.0.2.1"}`, `{"peerLink":"eth0"}`, `{"members":[]}`, `{"members":["PortChannel10"]}`, `{"members":["PortChannel20","PortChannel20"]}`, `{"sessionTimeout":1}`, `{"keepaliveInterval":61}`, `{"sessionTimeout":2}`, `{"localAddress":"0.0.0.0"}`, `{"peerAddress":"224.0.0.1"}`},
	"VXLANTunnel": {`{"name":"vtep|evil"}`, `{"sourceAddress":"2001:db8::1"}`, `{"evpnNVO":""}`},
	"VLANVNI":     {`{"vlanID":4095}`, `{"vni":0}`, `{"vni":16777216}`, `{"routeDistinguisher":"bad"}`, `{"routeDistinguisher":"4294967295:65536"}`, `{"importRouteTargets":[]}`, `{"exportRouteTargets":["65000:10","65000:10"]}`, `{"importRouteTargets":["192.0.2.1:65536"]}`},
	"EVPNPeer":    {`{"vrf":"VrfBlue"}`, `{"remoteASN":0}`, `{"address":"::ffff:192.0.2.2"}`, `{"localAddress":"192.0.2.1"}`, `{"adminState":"Enabled"}`},
}

func TestRedundancyContracts(t *testing.T) {
	for _, tc := range redundancyTestSpecs {
		t.Run(tc.kind, func(t *testing.T) {
			obj := networkTestObject(t, tc.kind, tc.spec)
			before := obj.DeepCopyObject()
			req, target, err := networkDesired(tc.kind, obj)
			if err != nil || target != tc.target {
				t.Fatalf("target=%s err=%v", target, err)
			}
			if !reflect.DeepEqual(before, obj) {
				t.Fatal("defaulting mutated source")
			}
			var spec map[string]any
			if err := json.Unmarshal(req.Spec, &spec); err != nil {
				t.Fatal(err)
			}
			if tc.kind == "MLAG" && (spec["keepaliveInterval"] != float64(1) || spec["sessionTimeout"] != float64(30)) {
				t.Fatal("missing MLAG defaults")
			}
			if tc.kind == "EVPNPeer" && (spec["adminState"] != "Down" || spec["vrf"] != "default" || spec["address"] != "2001:db8::2") {
				t.Fatal("missing EVPN normalization")
			}
		})
	}
}

func TestRedundancyRejectInvalidSpecs(t *testing.T) {
	for _, tc := range redundancyTestSpecs {
		for _, bad := range redundancyInvalidFields[tc.kind] {
			t.Run(tc.kind+bad, func(t *testing.T) {
				obj := networkTestObject(t, tc.kind, tc.spec)
				spec, _, _ := networkFields(obj)
				if err := json.Unmarshal([]byte(bad), spec); err != nil {
					t.Fatal(err)
				}
				if _, _, err := networkDesired(tc.kind, obj); err == nil {
					t.Fatal("invalid redundancy spec accepted")
				}
			})
		}
	}
}

func TestVLANVNIOverlap(t *testing.T) {
	for _, mode := range []string{"vlan", "vni", "RD", "RT", "disjoint"} {
		t.Run(mode, func(t *testing.T) {
			m := networkTestObject(t, "VLANVNI", redundancyTestSpecs[2].spec).(*api.SwitchVLANVNI)
			other := m.DeepCopy()
			other.Spec.Tunnel, other.Spec.VLANID, other.Spec.VNI, other.Spec.RouteDistinguisher = "other", 11, 10011, "65000:11"
			other.Spec.ImportRouteTargets, other.Spec.ExportRouteTargets = []api.RouteIdentifier{"65000:11"}, []api.RouteIdentifier{"65000:11"}
			switch mode {
			case "vlan":
				other.Spec.VLANID = 10
			case "vni":
				other.Spec.VNI = 10010
			case "RD":
				other.Spec.RouteDistinguisher = "65000:10"
			case "RT":
				other.Spec.ExportRouteTargets = []api.RouteIdentifier{"65000:10"}
			}
			if got := vlanVNIOverlap(m, other); got != (mode != "disjoint") {
				t.Fatalf("overlap = %t", got)
			}
		})
	}
}
