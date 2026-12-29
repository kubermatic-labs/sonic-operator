// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"fmt"

	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/nativeprog"
)

// frrMigrationStartLimitHit is the reason when systemd refuses to start
// bgp.service because of its start limit (SONiC: 3 starts in 20 minutes). A
// start refused this way leaves bgp.service stopped until somebody starts
// it: systemd does not retry, and the switchlet neither repeats a dispatched
// restart nor resets the host's limit.
const frrMigrationStartLimitHit frrMigrationDiagnostic = "BGPServiceStartLimitHit"

// frrMigrationStartLimitError reports the start limit with what systemd
// says of it.
type frrMigrationStartLimitError struct{ *nativeprog.StartLimit }

func (e *frrMigrationStartLimitError) Error() string {
	return fmt.Sprintf("%s: systemd refused to start bgp.service because of %s, so bgp.service is not running; the switchlet does not start it or reset the limit itself: %s", frrMigrationStartLimitHit, e.StartLimit, e.ManualStep("bgp"))
}

func (e *frrMigrationStartLimitError) Unwrap() error { return frrMigrationStartLimitHit }

// frrMigrationStartLimit returns a *frrMigrationStartLimitError when
// bgp.service's last start was refused by its start limit, else nil. A
// failed read is nil: the caller's own error stands.
func frrMigrationStartLimit(ctx context.Context) error {
	data, err := runFRRMigration(ctx, frrMigrationStartLimitProbe)
	if err != nil {
		return nil
	}
	if limit := nativeprog.ParseStartLimit(data); limit != nil {
		return &frrMigrationStartLimitError{limit}
	}
	return nil
}
