// SPDX-License-Identifier: Apache-2.0

// Package profiles embeds the qualified host profiles, so that the generated
// ZTP script can install the one that matches the switch's SONiC image.
package profiles

import "embed"

// FS holds every host profile, one JSON file per SONiC image.
//
//go:embed *.json
var FS embed.FS
