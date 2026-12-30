// SPDX-License-Identifier: Apache-2.0

// Package importtest holds example configurations of switches for the tests of
// the import. Every name, address and secret in them is made up.
package importtest

import (
	"embed"
	"encoding/json"
	"fmt"
	"strings"
)

//go:embed *.json
var files embed.FS

// Fixtures are the names of the example configurations: a leaf with VLANs,
// LAGs and routing, a switch with traffic policies, a leaf with an EVPN
// overlay, and one of an MLAG pair in the traditional FRR mode. The first two
// and the last also hold settings that no kind covers.
var Fixtures = []string{"leaf", "traffic", "fabric", "mlag"}

// Load returns an example as a snapshot of CONFIG_DB, keyed TABLE|key. The
// files have the format of config_db.json.
func Load(name string) map[string]map[string]string {
	raw, err := files.ReadFile(name + ".json")
	if err != nil {
		panic(err)
	}
	var tables map[string]map[string]map[string]any
	if err := json.Unmarshal(raw, &tables); err != nil {
		panic(fmt.Sprintf("%s: %v", name, err))
	}
	db := map[string]map[string]string{}
	for table, rows := range tables {
		for key, fields := range rows {
			row := map[string]string{}
			for f, v := range fields {
				list, ok := v.([]any)
				if !ok {
					row[f] = v.(string)
					continue
				}
				// CONFIG_DB stores a list under the field's name and an @.
				var items []string
				for _, item := range list {
					items = append(items, item.(string))
				}
				row[f+"@"] = strings.Join(items, ",")
			}
			db[table+"|"+key] = row
		}
	}
	return db
}
