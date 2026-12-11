// SPDX-License-Identifier: Apache-2.0

package agent_server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"log"
	"time"

	agenterrors "github.com/kubermatic-labs/sonic-operator/internal/agent/errors"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/sonic"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/txn"
	pb "github.com/kubermatic-labs/sonic-operator/pkg/agent/proto"
	"google.golang.org/protobuf/proto"
)

var (
	switchConfigTransactions         = flag.Bool("switchconfig-transactions", false, "Apply SwitchConfig generations through the transaction engine: snapshot, journal, commit-confirm with rollback at the deadline, and a failed-generation latch. Requires --transaction-journal-dir and --network-journal-dir")
	transactionJournalDir            = flag.String("transaction-journal-dir", "", "Private persistent absolute directory of the transaction journal; required with --switchconfig-transactions")
	transactionDeadline              = flag.Duration("transaction-deadline", txn.DefaultDeadline, "Commit-confirm deadline of a SwitchConfig generation on the boot-relative clock")
	allowTransactionsWithoutWatchdog = flag.Bool("allow-transactions-without-watchdog", false, "Apply SwitchConfig generations although the independent rollback watchdog (sonic-operator-host-recovery with transactionJournalDir) is not running. Then only the agent's own deadline timer rolls back, and a crashed or hung agent cannot. Lab use only")
	transactionConfirmSettle         = flag.Duration("transaction-confirm-settle", txn.DefaultConfirmSettle, "How long after verification a confirmation of a SwitchConfig generation is refused as too early, so that a delayed cut of the management path shows first; capped at half the confirm window (a quarter of the deadline)")
)

// transactionOptions configure the transaction engine of SwitchConfig
// generations.
type transactionOptions struct {
	Enabled       bool
	Dir           string
	Deadline      time.Duration
	ConfirmSettle time.Duration
	// AllowWithoutWatchdog skips the check that the independent rollback
	// watchdog runs (--allow-transactions-without-watchdog).
	AllowWithoutWatchdog bool
}

// switchConfigDigest binds a generation to its exact entries.
func switchConfigDigest(request *pb.ApplySwitchConfigRequest) (string, error) {
	data, err := proto.MarshalOptions{Deterministic: true}.Marshal(&pb.ApplySwitchConfigRequest{SwitchConfigUid: request.GetSwitchConfigUid(), Generation: request.GetGeneration(), Entries: request.GetEntries(), Ownership: request.GetOwnership()})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

// verifySwitchConfig reads every entry back. It fails unless every entry's
// configuration is verified in CONFIG_DB.
func (s *proxyServer) verifySwitchConfig(ctx context.Context, request *pb.ApplySwitchConfigRequest) (*pb.ApplySwitchConfigResponse, error) {
	out := &pb.ApplySwitchConfigResponse{Status: &pb.Status{}, Generation: request.GetGeneration()}
	var failed error
	for _, entry := range request.GetEntries() {
		result := &pb.SwitchConfigEntryResult{Source: entry.GetSource(), Attempted: true}
		out.Results = append(out.Results, result)
		response, err := s.networkResource(ctx, entry.GetNetwork(), "get")
		switch {
		case err != nil:
			result.Status = &pb.Status{Code: agenterrors.SERVER_ERROR, Message: err.Error()}
		case response.GetStatus().GetCode() != 0:
			result.Status = response.GetStatus()
		default:
			result.Status = &pb.Status{}
		}
		result.Network = response.GetResult()
		if failed == nil {
			switch {
			case result.Status.GetCode() != 0:
				failed = fmt.Errorf("%s: %s", entry.GetSource(), result.Status.GetMessage())
			case !result.GetNetwork().GetConfigurationVerified():
				failed = fmt.Errorf("%s: configuration not verified", entry.GetSource())
			}
		}
	}
	return out, failed
}

// applySwitchConfigTransaction applies a validated generation through the
// transaction engine. The first call applies and verifies it and answers
// CONFIRMATION_REQUIRED. The same generation sent again over a different
// connection before the deadline is the confirmation: it is verified again,
// persisted and answered with status 0. Otherwise the engine rolls the
// generation back at the deadline and latches it: it is answered with
// ROLLED_BACK and not attempted again until the generation changes.
func (s *proxyServer) applySwitchConfigTransaction(ctx context.Context, request *pb.ApplySwitchConfigRequest) *pb.ApplySwitchConfigResponse {
	notAttempted := func(code uint32, message string) *pb.ApplySwitchConfigResponse {
		out := &pb.ApplySwitchConfigResponse{Status: &pb.Status{Code: code, Message: message}, Generation: request.GetGeneration()}
		for _, entry := range request.GetEntries() {
			out.Results = append(out.Results, &pb.SwitchConfigEntryResult{Source: entry.GetSource(), Status: &pb.Status{Code: code, Message: "not attempted: " + message}})
		}
		return out
	}
	digest, err := switchConfigDigest(request)
	if err != nil {
		return notAttempted(agenterrors.SERVER_ERROR, err.Error())
	}
	round, err := s.prepareOwnership(ctx, request)
	if err != nil {
		return notAttempted(agenterrors.SERVER_ERROR, "ownership: "+err.Error())
	}
	var applied, verified *pb.ApplySwitchConfigResponse
	plan := txn.Plan{
		Generation: txn.Generation{UID: request.GetSwitchConfigUid(), Number: request.GetGeneration(), Digest: digest},
		Groups:     []string{sonic.NetworkTableGroup},
		Apply: func(ctx context.Context) error {
			// Dropped claims are deleted first, so that their fields are
			// free for the entries of this generation.
			if round != nil {
				if err := s.deleteClaims(ctx, round); err != nil {
					return err
				}
			}
			applied = s.dispatchSwitchConfig(ctx, request)
			if applied.GetStatus().GetCode() != 0 {
				return errors.New(applied.GetStatus().GetMessage())
			}
			return nil
		},
		Verify: func(ctx context.Context) error {
			var err error
			verified, err = s.verifySwitchConfig(ctx, request)
			return err
		},
	}
	report, err := s.transactions.Apply(ctx, plan, hostConnection(ctx))
	if err != nil && report.Outcome == "" {
		return notAttempted(agenterrors.SERVER_ERROR, "transaction: "+err.Error())
	}
	out := verified
	if out == nil {
		out = applied
	}
	if out == nil {
		// A repeated call that ran neither apply nor verify.
		out, _ = s.verifySwitchConfig(ctx, request)
	}
	if round != nil {
		out.Ownership = round.state()
		out.Deleted, out.DeleteBlocked = round.deleted, round.blocked
	}
	switch report.Outcome {
	case txn.OutcomeApplied:
		out.Status = &pb.Status{}
		if round != nil && (round.known || round.confirmed) {
			if err := s.recordOwnership(ctx, request, round); err != nil {
				out.Status = &pb.Status{Code: agenterrors.SERVER_ERROR, Message: fmt.Sprintf("generation %d applied, but the ownership record was not saved: %v", request.GetGeneration(), err)}
			}
		}
	case txn.OutcomeAwaitingConfirmation:
		message := fmt.Sprintf("generation %d applied and verified in transaction %s; confirm by sending it again over a new connection within %s, or it is rolled back", request.GetGeneration(), report.Transaction, report.Remaining.Round(time.Second))
		if report.Reason != "" {
			message = report.Reason + "; " + message
		}
		out.Status = &pb.Status{Code: agenterrors.CONFIRMATION_REQUIRED, Message: message}
	case txn.OutcomeRolledBack:
		message := fmt.Sprintf("generation %d rolled back: %s; not attempted again until the generation changes", request.GetGeneration(), report.Reason)
		if err != nil {
			message += fmt.Sprintf(" (rollback incomplete, retrying; writes stay frozen: %v)", err)
		}
		out.Status = &pb.Status{Code: agenterrors.ROLLED_BACK, Message: message}
		for _, r := range out.Results {
			r.Attempted = true
			if r.GetStatus().GetCode() == 0 {
				r.Status = &pb.Status{Code: agenterrors.ROLLED_BACK, Message: message}
			}
		}
	}
	return out
}

// configureTransactions opens the transaction engine for SwitchConfig
// generations, installs its write guard and starts recovery and the deadline
// timer. Writes are refused until recovery completes.
func configureTransactions(ctx context.Context, backend any, server *proxyServer, o transactionOptions) error {
	if !o.Enabled {
		if o.Dir != "" {
			return fmt.Errorf("--transaction-journal-dir requires --switchconfig-transactions")
		}
		if o.AllowWithoutWatchdog {
			return fmt.Errorf("--allow-transactions-without-watchdog requires --switchconfig-transactions")
		}
		return nil
	}
	if o.Dir == "" {
		return fmt.Errorf("--switchconfig-transactions requires --transaction-journal-dir")
	}
	b, ok := backend.(interface {
		NetworkTransactionGroup() (txn.Group, error)
		SetTransactionGuard(func(context.Context) error)
	})
	if !ok {
		return fmt.Errorf("backend does not support transactions")
	}
	group, err := b.NetworkTransactionGroup()
	if err != nil {
		return err
	}
	opts := txn.Options{Deadline: o.Deadline, ConfirmSettle: o.ConfirmSettle}
	if o.AllowWithoutWatchdog {
		log.Printf("WARNING: --allow-transactions-without-watchdog: SwitchConfig generations are applied without the independent rollback watchdog")
	} else {
		// The engine refuses to apply unless the independent watchdog has
		// recently completed a pass over this journal.
		opts.Watchdog = &txn.HeartbeatWatchdog{Dir: o.Dir, Groups: []string{group.Name()}}
	}
	engine, err := txn.Open(o.Dir, []txn.Group{group}, opts)
	if err != nil {
		return err
	}
	b.SetTransactionGuard(engine.Guard)
	server.transactions = engine
	go func() {
		for {
			err := engine.Recover(ctx)
			if err == nil {
				break
			}
			log.Printf("transaction journal recovery failed, retrying: %v", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(5 * time.Second):
			}
		}
		engine.Run(ctx)
	}()
	return nil
}
