// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

var networkTestSpecs = []struct{ kind, spec string }{
	{"PortChannel", `{"name":"PortChannel10","members":["Ethernet0","Ethernet4"]}`},
	{"VRF", `{"name":"VrfBlue"}`},
	{"L3Interface", `{"name":"Vlan10","addresses":["192.0.2.1/24","2001:db8::1/64"]}`},
	{"StaticRoute", `{"prefix":"203.0.113.0/24","nextHops":[{"address":"192.0.2.2"}]}`},
	{"BGP", `{"localASN":65001,"routerID":"192.0.2.1"}`},
	{"BGPPeer", `{"address":"192.0.2.2","remoteASN":65002,"addressFamilies":["ipv4Unicast"]}`},
	{"DHCPRelay", `{"vlanID":10,"ipv4Servers":["192.0.2.10"],"ipv6Servers":["2001:db8::10"]}`},
	{"ACLPolicy", `{"name":"edge","family":"IPv4","defaultAction":"Drop","rules":[{"name":"web","priority":100,"action":"Permit","protocol":6,"destinationPort":443}]}`},
	{"ACLBinding", `{"policy":"edge","interfaces":["Ethernet0","PortChannel10"]}`},
	{"QoSMap", `{"name":"dscp","type":"DSCPToTC","entries":[{"from":0,"to":0},{"from":46,"to":5}]}`},
	{"Scheduler", `{"name":"weighted","algorithm":"DWRR","weight":10}`},
	{"QoSBinding", `{"interfaceName":"Ethernet0","dscpToTC":"dscp","queues":[{"index":0,"scheduler":"weighted"}]}`},
}

// networkTestObject returns an object of the kind on the switch leaf, in
// Manage, with the given spec.
func networkTestObject(t *testing.T, kind, spec string) client.Object {
	t.Helper()
	obj, _, err := networkObjects(kind)
	if err != nil {
		t.Fatal(err)
	}
	payload := `{"metadata":{"name":"claim","uid":"claim-uid","generation":1},"spec":{"switchRef":{"name":"leaf"},"managementPolicy":"Manage",` + strings.TrimPrefix(spec, "{") + `}`
	if err := json.Unmarshal([]byte(payload), obj); err != nil {
		t.Fatal(err)
	}
	return obj
}

// isTrafficKind is true for the ACL and QoS kinds of networkTestSpecs.
func isTrafficKind(kind string) bool {
	return slices.Contains([]string{"ACLPolicy", "ACLBinding", "QoSMap", "Scheduler", "QoSBinding"}, kind)
}

func TestNetworkRequestDefaults(t *testing.T) {
	t.Parallel()
	for _, resource := range networkTestSpecs {
		t.Run(resource.kind, func(t *testing.T) {
			t.Parallel()
			obj := networkTestObject(t, resource.kind, resource.spec)
			req, _, err := networkDesired(resource.kind, obj)
			if err != nil {
				t.Fatal(err)
			}
			var spec map[string]any
			if err := json.Unmarshal(req.Spec, &spec); err != nil {
				t.Fatal(err)
			}
			if spec["switchRef"].(map[string]any)["name"] != "leaf" || spec["managementPolicy"] != "Manage" {
				t.Fatalf("missing common fields: %s", req.Spec)
			}
			switch resource.kind {
			case "PortChannel":
				if spec["minLinks"] != float64(1) || spec["mtu"] != float64(9100) || spec["lacpMode"] != "active" || spec["adminState"] != "Up" {
					t.Fatalf("bad defaults: %s", req.Spec)
				}
			case "BGPPeer":
				if spec["adminState"] != "Down" || spec["maxPrefixes"] != float64(1000) {
					t.Fatalf("unsafe defaults: %s", req.Spec)
				}
			case "BGP":
				if prefixes, ok := spec["prefixes"]; ok && len(prefixes.([]any)) != 0 {
					t.Fatal("default advertises prefixes")
				}
			case "L3Interface":
				if spec["addresses"].([]any)[0] != "192.0.2.1/24" {
					t.Fatal("host bits lost")
				}
			case "StaticRoute":
				if spec["nextHops"].([]any)[0].(map[string]any)["distance"] != float64(1) {
					t.Fatal("distance default lost")
				}
			}
		})
	}
}

func TestNetworkInvalidSpecs(t *testing.T) {
	t.Parallel()
	for _, resource := range networkTestSpecs {
		for _, bad := range []string{"reference", "policy", "value", "duplicate"} {
			t.Run(resource.kind+"/"+bad, func(t *testing.T) {
				t.Parallel()
				obj := networkTestObject(t, resource.kind, resource.spec)
				fields := map[string]any{}
				switch bad {
				case "reference":
					fields["switchRef"] = map[string]any{"name": ""}
				case "policy":
					fields["managementPolicy"] = "manage"
				case "value":
					if isTrafficKind(resource.kind) {
						fields = trafficInvalidFields(resource.kind, false)
					}
					switch resource.kind {
					case "PortChannel":
						fields["lacpMode"] = "static"
					case "VRF":
						fields["name"] = "mgmt"
					case "L3Interface":
						fields["addresses"] = []string{"192.0.2.1/99"}
					case "StaticRoute":
						fields["prefix"] = "192.0.2.1/24"
					case "BGP":
						fields["localASN"] = 0
					case "BGPPeer":
						fields["address"] = "2001:db8::bad::1"
					case "DHCPRelay":
						fields["ipv6Servers"] = []string{"192.0.2.1"}
					}
				case "duplicate":
					if isTrafficKind(resource.kind) {
						fields = trafficInvalidFields(resource.kind, true)
					}
					switch resource.kind {
					case "PortChannel":
						fields["members"] = []string{"Ethernet0", "Ethernet0"}
					case "VRF":
						fields["name"] = "default"
					case "L3Interface":
						fields["addresses"] = []string{"2001:db8::1/64", "2001:0db8::1/64"}
					case "StaticRoute":
						fields["nextHops"] = []any{map[string]any{"address": "192.0.2.2"}, map[string]any{"address": "192.0.2.2"}}
					case "BGP":
						fields["prefixes"] = []string{"192.0.2.0/24", "192.0.2.0/24"}
					case "BGPPeer":
						fields["addressFamilies"] = []string{"ipv4Unicast", "ipv4Unicast"}
					case "DHCPRelay":
						fields["ipv6Servers"] = []string{"2001:db8::1", "2001:0db8::1"}
					}
				}
				raw, err := json.Marshal(map[string]any{"spec": fields})
				if err != nil {
					t.Fatal(err)
				}
				if err := json.Unmarshal(raw, obj); err != nil {
					t.Fatal(err)
				}
				if _, _, err := networkDesired(resource.kind, obj); err == nil {
					t.Fatal("invalid spec accepted")
				}
			})
		}
	}
}
