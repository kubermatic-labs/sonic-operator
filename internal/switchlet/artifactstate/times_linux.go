// SPDX-License-Identifier: Apache-2.0

package artifactstate

import (
	"fmt"
	"syscall"
)

func fileTimes(s *syscall.Stat_t) string {
	return fmt.Sprintf("%d.%d:%d.%d", s.Mtim.Sec, s.Mtim.Nsec, s.Ctim.Sec, s.Ctim.Nsec)
}
