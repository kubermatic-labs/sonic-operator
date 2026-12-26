// SPDX-License-Identifier: Apache-2.0

package switchlet

import (
	"context"
	"errors"
	"fmt"
)

// Prove shows that this process does a switchlet's work: it has read its
// SwitchConfig, reads the transaction journal, and reaches kube-apiserver over
// a new connection, where it renews the switch's Lease with the enrolled
// certificate. The artifact supervisor keeps a new switchlet version only
// after that. It applies nothing.
func (s *Switchlet) Prove(ctx context.Context) error {
	if !s.informer.HasSynced() {
		return errors.New("the SwitchConfig was not read from kube-apiserver yet")
	}
	if _, err := s.cfg.Applier.EngineStatus(ctx); err != nil {
		return fmt.Errorf("transaction journal: %w", err)
	}
	k, err := newKubeClients(s.cfg.Endpoint, s.cfg.Credentials, s.cfg.RequestTimeout)
	if err != nil {
		return err
	}
	defer k.close()
	if err := s.renewLease(ctx, k.core); err != nil {
		return fmt.Errorf("report to kube-apiserver: %w", err)
	}
	return nil
}
