// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"testing"

	"github.com/redis/go-redis/v9"
)

func TestConfigDBWriteIsNeverReplayed(t *testing.T) {
	t.Parallel()
	m, dbs, _ := newTestBackend(t)
	var evaluated bool
	dbs["CONFIG_DB"].before = func(_ context.Context, cmd redis.Cmder) {
		if cmd.Name() == "eval" {
			evaluated = true
			if !cmd.NoRetry() {
				t.Error("a write must not be replayed after an ambiguous transport failure")
			}
		}
	}
	_, err := m.casVLANChange(t.Context(), "", vlanChangeDB{}, vlanChangeDB{"VLAN|Vlan100": {"vlanid": "100"}})
	if !evaluated || err == nil {
		t.Fatalf("evaluated=%v err=%v", evaluated, err)
	}
}
