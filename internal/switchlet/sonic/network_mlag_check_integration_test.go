//go:build integration

// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"errors"
	"os/exec"
	"reflect"
	"strings"
	"testing"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
)

// The read-only check says what a write would do, and changes neither
// CONFIG_DB nor the journal.
func TestCheckMLAGAgreesWithEnsure(t *testing.T) {
	spec := func(old, new string) func(*swtypes.NetworkRequest) {
		return func(r *swtypes.NetworkRequest) { r.Spec = []byte(strings.Replace(mlagTestSpec, old, new, 1)) }
	}
	for _, tc := range []struct {
		name string
		// applied writes the request of mlagTestSpec first.
		applied     bool
		seed        func(vlanChangeDB)
		request     func(*swtypes.NetworkRequest)
		missing     bool
		unreachable bool
		reason      string
		message     string
	}{
		{name: "a new pair", reason: api.SwitchConfigMLAGReasonEligible},
		{name: "the applied section", applied: true, reason: api.SwitchConfigMLAGReasonEligible},
		{name: "another member", seed: func(db vlanChangeDB) {
			db["PORT|Ethernet8"] = map[string]string{"lanes": "8"}
			db["PORTCHANNEL|PortChannel20"] = map[string]string{"admin_status": "up"}
			db["PORTCHANNEL_MEMBER|PortChannel20|Ethernet8"] = map[string]string{"NULL": "NULL"}
		}, applied: true, request: spec(`["PortChannel10"]`, `["PortChannel10","PortChannel20"]`), reason: api.SwitchConfigMLAGReasonEligible},
		{name: "no consumers", missing: true, reason: api.SwitchConfigMLAGReasonConsumer, message: "iccpd"},
		{name: "a missing port channel", seed: func(db vlanChangeDB) { delete(db, "PORTCHANNEL|PortChannel10") }, reason: api.SwitchConfigMLAGReasonDependency, message: "PortChannel10"},
		{name: "a foreign domain", seed: func(db vlanChangeDB) { db["MCLAG_DOMAIN|7"] = map[string]string{"peer_ip": "192.0.2.7"} }, reason: api.SwitchConfigMLAGReasonDependency, message: "one domain"},
		{name: "an unreachable peer", unreachable: true, reason: api.SwitchConfigMLAGReasonUnreachable},
		{name: "a changed timer", applied: true, request: spec(`"members"`, `"keepaliveInterval":2,"members"`), reason: api.SwitchConfigMLAGReasonConflict, message: "keepalive_interval=1, this section wants 2"},
		{name: "a removed member", applied: true, request: spec(`["PortChannel10"]`, `[]`), reason: api.SwitchConfigMLAGReasonConflict, message: "MCLAG_INTERFACE|1|PortChannel10"},
		{name: "another owner", applied: true, request: func(r *swtypes.NetworkRequest) { r.OwnerID = "other" }, reason: api.SwitchConfigMLAGReasonConflict, message: "another owner"},
		{name: "a foreign value", seed: func(db vlanChangeDB) {
			db["MCLAG_DOMAIN|1"] = map[string]string{"peer_ip": "192.0.2.9"}
		}, reason: api.SwitchConfigMLAGReasonConflict, message: "peer_ip=192.0.2.9"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, db, _, saves := networkEngineFixture(t)
			m.planNetwork = nil
			mlagTestStateDB(t, m, db)
			seed := mlagTestDB()
			if tc.seed != nil {
				tc.seed(seed)
			}
			for key, fields := range seed {
				if err := db.HSet(t.Context(), key, fields).Err(); err != nil {
					t.Fatal(err)
				}
			}
			if tc.applied {
				if _, st := m.EnsureNetworkResource(mlagContext(t, mlagTestRunner), mlagTestRequest()); st != nil {
					t.Fatal(st)
				}
			}
			ctx := mlagContext(t, func(cmd *exec.Cmd) ([]byte, error) {
				if tc.missing {
					return nil, errors.New("no iccpd")
				}
				return mlagTestRunner(cmd)
			}, func(k *fakeKernel) {
				if tc.unreachable {
					clear(k.routes)
				}
			})
			r := mlagTestRequest()
			if tc.request != nil {
				tc.request(r)
			}
			before, _, err := m.vlanChangeSnapshot(ctx)
			if err != nil {
				t.Fatal(err)
			}
			claims, _ := m.NetworkClaims(ctx)
			n := *saves
			reason, message, err := m.CheckMLAG(ctx, r)
			if err != nil || reason != tc.reason || !strings.Contains(message, tc.message) || message == "" {
				t.Fatalf("check: %s %q %v, want %s %q", reason, message, err, tc.reason, tc.message)
			}
			after, _, err := m.vlanChangeSnapshot(ctx)
			held, _ := m.NetworkClaims(ctx)
			if err != nil || !reflect.DeepEqual(before, after) || !reflect.DeepEqual(claims, held) || *saves != n {
				t.Fatalf("the check changed something: %v %v", held, err)
			}
			_, st := m.EnsureNetworkResource(ctx, r)
			if (st == nil) != (reason == api.SwitchConfigMLAGReasonEligible) {
				t.Fatalf("the check says %s, the write %v", reason, st)
			}
		})
	}
}
