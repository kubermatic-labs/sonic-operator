// SPDX-License-Identifier: Apache-2.0

package types

import (
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"
)

// SwitchletOwnerPrefix starts every owner ID the switchlet derives. The
// manager's push delivery uses the UIDs of the source objects instead.
const SwitchletOwnerPrefix = "switchlet-"

// SwitchletOwnerID is the owner of the object of kind with target that the
// switchlet delivers.
func SwitchletOwnerID(kind, target string) string {
	sum := sha256.Sum256([]byte(kind + "|" + target))
	return SwitchletOwnerPrefix + hex.EncodeToString(sum[:])[:40]
}

// SwitchletVLANOwnerID is the owner of a VLAN that the switchlet delivers for
// the SwitchVLAN with the UID ownerID. Without ownerID it is the owner that
// depends on the VLAN ID only, which every VLAN had before the SwitchConfig
// carried the owner.
func SwitchletVLANOwnerID(id uint32, ownerID string) string {
	target := strconv.FormatUint(uint64(id), 10)
	if ownerID != "" {
		target += "/" + ownerID
	}
	return SwitchletOwnerID("VLAN", target)
}

// IsSwitchletOwner reports whether the switchlet derived the owner ID.
func IsSwitchletOwner(ownerID string) bool { return strings.HasPrefix(ownerID, SwitchletOwnerPrefix) }
