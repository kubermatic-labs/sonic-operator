// SPDX-License-Identifier: Apache-2.0
package artifact

import (
	"encoding/binary"
	"encoding/json"
	"strings"
	"testing"
)

func bootstrapFixture(t *testing.T) Bundle {
	t.Helper()
	b := testBundle()
	image := []byte("image")
	policy, _ := json.Marshal(Policy{Baseline: b.Baseline, ImageSHA256: Digest(image)})
	// Structurally valid ELF input; the injected activator never executes it.
	elf := make([]byte, 120)
	copy(elf, []byte{'\x7f', 'E', 'L', 'F', 2, 1, 1})
	binary.LittleEndian.PutUint16(elf[16:], 2)
	binary.LittleEndian.PutUint16(elf[18:], 62)
	binary.LittleEndian.PutUint32(elf[20:], 1)
	binary.LittleEndian.PutUint64(elf[32:], 64)
	binary.LittleEndian.PutUint16(elf[52:], 64)
	binary.LittleEndian.PutUint16(elf[54:], 56)
	binary.LittleEndian.PutUint16(elf[56:], 1)
	binary.LittleEndian.PutUint32(elf[64:], 1)
	b.Bootstrap = &Bootstrap{Supervisor: elf, SupervisorSHA256: Digest(elf), Policy: policy, PolicySHA256: Digest(policy), UnitSHA256: Digest([]byte(SupervisorUnit))}
	return b
}
func TestBootstrapMigrationIsNotPartOfTheIdentity(t *testing.T) {
	b := bootstrapFixture(t)
	with := *b.Bootstrap
	with.MigrationFrom = strings.Repeat("c", 64)
	approved := b
	approved.Bootstrap = &with
	if b.Identity() != approved.Identity() {
		t.Fatal("migration approval changed the bundle identity")
	}
	if b.Bootstrap.MigrationFrom != "" {
		t.Fatal("Identity mutated the bundle")
	}
	same := with
	same.MigrationFrom = same.PolicySHA256
	if err := same.Validate(false); err == nil {
		t.Fatal("bootstrap accepted itself as predecessor")
	}
}
