// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/kubermatic-labs/sonic-operator/internal/switchcommand"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/sonic"
)

// importBackend is what the Import command needs from the backend.
type importBackend interface {
	// ImportConfig returns the running configuration as specs of the
	// operator's kinds. It only reads, and reports no secret. It calls read
	// once it needs nothing more from the switch.
	ImportConfig(ctx context.Context, read func()) (*switchcommand.ImportReport, error)
}

var _ importBackend = (*sonic.SonicBackend)(nil)

// Import writes the import report to out, whole or not at all: a report that
// was cut would hide configuration.
func (c *switchletCommander) Import(ctx context.Context, read func(), out io.Writer) error {
	if c.server == nil {
		return fmt.Errorf("%w: Import", switchcommand.ErrNotSupported)
	}
	backend, ok := c.server.SwitchBackend.(importBackend)
	if !ok {
		return fmt.Errorf("%w: Import", switchcommand.ErrNotSupported)
	}
	report, err := backend.ImportConfig(ctx, read)
	if err != nil {
		return err
	}
	limit := switchlet.DefaultCommandOutput
	if b, ok := out.(*switchcommand.LimitedBuffer); ok {
		limit = b.Limit
	}
	raw, err := switchcommand.EncodeImport(report, limit)
	if errors.Is(err, switchcommand.ErrImportTooLarge) {
		return fmt.Errorf("%w; raise --switchlet-command-output-bytes on the switch (at most %d) and run the import again", err, switchlet.MaxCommandOutput)
	}
	if err != nil {
		return err
	}
	_, err = out.Write(raw)
	return err
}
