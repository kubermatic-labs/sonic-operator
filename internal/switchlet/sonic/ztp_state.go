// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"errors"

	"github.com/redis/go-redis/v9"
)

// ZTPState reports whether SONiC's own ZTP runs the switch (its table is in
// CONFIG_DB), and whether CONFIG_DB is loaded: `config reload` empties it and
// sets the marker again once it is filled.
func (m *SonicBackend) ZTPState(ctx context.Context) (active, loaded bool, err error) {
	rdb, err := m.ConnectContext(ctx, "CONFIG_DB")
	if err != nil {
		return false, false, err
	}
	profile, err := rdb.HGet(ctx, "ZTP|mode", "profile").Result()
	if err != nil && !errors.Is(err, redis.Nil) {
		return false, false, err
	}
	marker, err := rdb.Get(ctx, "CONFIG_DB_INITIALIZED").Result()
	if err != nil && !errors.Is(err, redis.Nil) {
		return false, false, err
	}
	return profile == "active", marker == "1", nil
}
