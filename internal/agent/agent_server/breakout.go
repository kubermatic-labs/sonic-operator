// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package agent_server

import (
	"fmt"
	"path/filepath"
)

func configureBreakoutJournal(backend any, dir string, allow, readOnly bool) error {
	if dir == "" {
		if allow && !readOnly {
			return fmt.Errorf("--breakout-journal-dir is required when breakout writes are enabled")
		}
		return nil
	}
	if !filepath.IsAbs(dir) {
		return fmt.Errorf("--breakout-journal-dir must be an absolute path")
	}
	// Only the backend opens and validates the private journal. Reads must not
	// initialize it, but startup can configure it for pending-operation inspection.
	journal, ok := backend.(interface{ ConfigureBreakoutJournal(string) error })
	if !ok {
		return fmt.Errorf("backend does not support breakout journals")
	}
	if err := journal.ConfigureBreakoutJournal(dir); err != nil {
		return fmt.Errorf("configure breakout journal: %w", err)
	}
	return nil
}
