// SPDX-License-Identifier: Apache-2.0
package sonic

import (
	"context"

	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/artifactstate"
)

type artifactRecoveryKey struct{}

func (m *SonicBackend) artifactAdmission(ctx context.Context) error {
	if recovery, _ := ctx.Value(artifactRecoveryKey{}).(bool); recovery {
		return artifactstate.CheckRecovery(m.artifactStateDir)
	}
	return artifactstate.CheckPending(m.artifactStateDir)
}
func (j *vlanAuthorityJournal) artifactPublication(existingPending bool) error {
	if existingPending {
		return artifactstate.CheckRecovery(j.artifactDir)
	}
	return artifactstate.CheckPending(j.artifactDir)
}
