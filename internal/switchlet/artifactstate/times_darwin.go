// SPDX-License-Identifier: Apache-2.0

package artifactstate

import (
	"fmt"
	"syscall"
)

// fileTimes lets kubectl sonic build on macOS; the switchlet runs on Linux only.
func fileTimes(s *syscall.Stat_t) string {
	return fmt.Sprintf("%d.%d:%d.%d", s.Mtimespec.Sec, s.Mtimespec.Nsec, s.Ctimespec.Sec, s.Ctimespec.Nsec)
}
