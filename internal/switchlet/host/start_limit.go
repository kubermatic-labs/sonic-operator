// SPDX-License-Identifier: Apache-2.0
package host

import (
	"context"
	"errors"
	"fmt"

	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/nativeprog"
)

// ErrStartLimit: systemd refused to start a service because of its start
// limit (SONiC's snmp.service: 3 starts in 20 minutes). The switchlet reports the
// limit and neither resets nor bypasses it.
var ErrStartLimit = errors.New("ServiceStartLimitHit")

const snmpService = "snmp.service"

// startLimitError is an ErrNative with a cause and a manual step. It holds
// only the service's name and systemd's validated values, never a setting:
// an SNMP community is a credential.
type startLimitError struct {
	service string
	limit   *nativeprog.StartLimit
}

func (e *startLimitError) Error() string {
	state := fmt.Sprintf("%s is failed and stays so until it is started", e.service)
	if e.service == snmpService {
		// prepareSNMPActivation starts a stopped container with docker.
		state += "; a rollback starts only its stopped container (docker start), so SNMP can answer although the service is failed"
	}
	return fmt.Sprintf("%s: systemd refused to start %s because of %s: %s. The switchlet does not start the service or reset the limit itself: %s", ErrStartLimit, e.service, e.limit, state, e.limit.ManualStep(e.service))
}

func (e *startLimitError) Is(target error) bool {
	return target == ErrStartLimit || target == ErrNative
}

// startLimit returns a *startLimitError when systemd refused the last start
// of service for its start limit, else nil. It only reads. A failed read is
// nil: it is no proof of a refusal.
func (n *Native) startLimit(ctx context.Context, service string) error {
	data, err := n.run(ctx, nativeprog.StartLimitArgs(service)...)
	if err != nil {
		return nil
	}
	if limit := nativeprog.ParseStartLimit(data); limit != nil {
		return &startLimitError{service: service, limit: limit}
	}
	return nil
}

// startFailure is the error of a failed (re)start of service: the start
// limit when that refused it, else err.
func (n *Native) startFailure(ctx context.Context, service string, err error) error {
	if limit := n.startLimit(ctx, service); limit != nil {
		return limit
	}
	return err
}

type systemCandidateKey struct{}

// WithSystemCandidate records in ctx the System request that the transaction
// started with ctx applies, for the check of the system snapshot
// (refuseStartLimit).
func WithSystemCandidate(ctx context.Context, q Request) context.Context {
	return context.WithValue(ctx, systemCandidateKey{}, q)
}

// SystemCandidate returns the request WithSystemCandidate recorded.
func SystemCandidate(ctx context.Context) (Request, bool) {
	q, ok := ctx.Value(systemCandidateKey{}).(Request)
	return q, ok
}

// refuseStartLimit refuses a transaction whose System request q would restart
// snmpd while snmp.service is failed for its start limit and the container
// runs without it, as a rollback leaves them. Called with the snapshot, so
// nothing is written or journaled, and the generation is not latched: it is
// applied once the service has been started.
//
// The refusal also stands once systemd would allow a start again: systemd
// stops nothing when it restarts a failed service, so the running snmpd would
// keep its old configuration, and its SNMPv3 users could not be scrubbed.
// A stopped container is started without systemd and is not refused.
//
// A limit that is used up but has not refused a start yet cannot be seen:
// systemd does not report how many starts are left.
func (n *Native) refuseStartLimit(ctx context.Context, q Request) error {
	if q.System == nil || q.System.SNMP == nil {
		return nil
	}
	limit := n.startLimit(ctx, snmpService)
	if limit == nil {
		return nil
	}
	if c, err := n.snmpContainer(ctx); err != nil || !c.State.Running {
		return nil
	}
	// A setting that is in place is only claimed (EnsureWithin).
	if r, err := n.Observe(ctx, q); err == nil && r.ConfigurationVerified && r.RuntimeVerified && r.GatewayVerified {
		return nil
	}
	return fmt.Errorf("the system settings cannot be applied now, nothing was written: %w", limit)
}
