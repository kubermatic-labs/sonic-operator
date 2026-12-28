//go:build integration

// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
)

// Observe, adopt and extend a routed interface while another port has buffer
// rows, either found on the switch or written by the operator's own planners.
func TestNetworkL3ForeignBufferRowsRedis(t *testing.T) {
	for _, operator := range []bool{false, true} {
		name := "rows from the issue"
		if operator {
			name = "operator buffers"
		}
		t.Run(name, func(t *testing.T) {
			m, rdb, _, _ := networkEngineFixture(t)
			// Real planners, CAS and journal. Only the native buffer gate and the
			// runtime evidence are replaced.
			m.planNetwork = func(db vlanChangeDB, r *swtypes.NetworkRequest) (*networkPlan, error) {
				p, err := planNetworkResource(db, r)
				if err == nil {
					p.Preflight = nil
					p.Runtime = func(context.Context, *SonicBackend) (bool, json.RawMessage, error) { return true, nil, nil }
				}
				return p, err
			}
			for key, fields := range lagL3BufferDB() {
				if operator && strings.HasPrefix(key, "BUFFER_") {
					continue
				}
				if err := rdb.HSet(t.Context(), key, fields).Err(); err != nil {
					t.Fatal(err)
				}
			}
			if operator {
				for _, r := range lagL3OperatorBufferRequests() {
					if _, status := m.EnsureNetworkResource(t.Context(), r); status != nil {
						t.Fatalf("%s: %+v", r.Kind, status)
					}
				}
			}
			before, _, err := m.vlanChangeSnapshot(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			r := lagL3BufferRequest()
			got, status := m.GetNetworkResource(t.Context(), r)
			if status != nil || !got.Exists || !got.ConfigurationVerified || !got.RuntimeVerified {
				t.Fatalf("observe: %+v status=%+v", got, status)
			}
			if got, status = m.EnsureNetworkResource(t.Context(), r); status != nil || !got.ConfigurationVerified || !got.PersistenceVerified {
				t.Fatalf("adopt: %+v status=%+v", got, status)
			}
			r.Spec = json.RawMessage(`{"name":"Ethernet0","addresses":["192.0.2.1/31","2001:db8::1/127"]}`)
			if got, status = m.EnsureNetworkResource(t.Context(), r); status != nil || !got.ConfigurationVerified || !got.PersistenceVerified {
				t.Fatalf("add an address: %+v status=%+v", got, status)
			}
			before["INTERFACE|Ethernet0|2001:db8::1/127"] = map[string]string{"NULL": "NULL"}
			after, _, err := m.vlanChangeSnapshot(t.Context())
			if err != nil || !reflect.DeepEqual(before, after) {
				t.Fatalf("changed other rows: err=%v got=%v want=%v", err, after, before)
			}
			// The interface's own buffer row stays a refusal that changes nothing.
			if err := rdb.HSet(t.Context(), "BUFFER_PG|Ethernet0-4|7", "profile", "EXAMPLE_PROFILE").Err(); err != nil {
				t.Fatal(err)
			}
			if _, status = m.GetNetworkResource(t.Context(), r); status == nil || !strings.Contains(status.Message, "BUFFER_PG|Ethernet0-4|7") {
				t.Fatalf("own buffer row: %+v", status)
			}
		})
	}
}
