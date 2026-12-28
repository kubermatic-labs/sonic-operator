// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"encoding/json"
	"testing"
)

func TestNetworkPortDesired(t *testing.T) {
	obj := networkTestObject(t, "Port", `{"nativeName":"Ethernet0","handle":"port-0","adminState":"Down","speed":1000,"mtu":9100}`)
	r, target, err := networkDesired("Port", obj)
	if err != nil || target != "Ethernet0" {
		t.Fatalf("target=%s err=%v", target, err)
	}
	var spec map[string]any
	if err := json.Unmarshal(r.Spec, &spec); err != nil {
		t.Fatal(err)
	}
	if spec["speed"] != float64(1000) || spec["mtu"] != float64(9100) || spec["managementPolicy"] != "Manage" {
		t.Fatalf("wrong projection: %s", r.Spec)
	}
	if _, ok := spec["fec"]; ok {
		t.Fatal("invented omitted FEC")
	}
}
