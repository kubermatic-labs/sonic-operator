// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package errors

import (
	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
)

const (
	CLIENT_ERROR = 1
	SERVER_ERROR = 2

	BAD_REQUEST = 101
	// General-purpose errors
	NOT_FOUND            = 201
	ALREADY_EXISTS       = 202
	REDIS_HSET_FAIL      = 203
	REDIS_HGET_FAIL      = 204
	REDIS_KEY_CHECK_FAIL = 205

	// Transaction outcomes of a SwitchConfig generation.
	// CONFIRMATION_REQUIRED: applied and verified; send the same generation
	// again over a new connection before the deadline to confirm it.
	CONFIRMATION_REQUIRED = 301
	// ROLLED_BACK: the generation was rolled back and is latched as failed
	// until the generation changes.
	ROLLED_BACK = 302
	// OWNERSHIP_REFUSED: the switch's ownership rules refused the entry: it
	// writes an observed key or a field of a shared key that is not owned.
	OWNERSHIP_REFUSED = 303
	// TRANSACTION_REQUIRED: the request requires the transaction engine
	// (require_transaction) and the switchlet runs without
	// --switchconfig-transactions. Nothing was written.
	TRANSACTION_REQUIRED = 304
	// NETWORK_OPERATION_PENDING: a pending network journal record that this
	// delivery may not complete blocks the transaction (require_transaction).
	// The switchlet completes only records of delivered kinds whose object the
	// delivery carries; any other record is left to the recovery of its
	// object (the controller's recovery finalizer, or a later delivery that
	// carries the object). Nothing was written.
	NETWORK_OPERATION_PENDING = 305
	// NOT_READY: the switch was not ready for the entry yet, and nothing of
	// the entry was written: a lock that another writer held past the
	// apply time, an artifact operation that started meanwhile, or a
	// runtime precondition such as a data-plane route that is down. An entry
	// that fails only because an entry of the same generation it depends on
	// was not ready is not ready either. Within
	// a transaction the generation is rolled back without being latched,
	// up to a bound, so that a later delivery applies it again.
	NOT_READY = 306
	// NOT_IN_FLIGHT: the request was confirm-only (confirm_only) and no
	// transaction of its generation whose entries it carries unchanged is in
	// flight, for example because a switchlet restart rolled it back. Nothing
	// was written; the request is not applied as a new transaction. When
	// the request carried more entries than the transaction it confirmed,
	// the others were not applied either.
	NOT_IN_FLIGHT = 307
	// INCONCLUSIVE: the generation was rolled back because it could not be
	// confirmed before the deadline, and could not be confirmed with the
	// previous configuration restored either. It is not latched, up to a
	// bound.
	INCONCLUSIVE = 308
)

func NewErrorStatus(code uint32, message string) *swtypes.Status {
	return &swtypes.Status{
		Code:    code,
		Message: message,
	}
}
