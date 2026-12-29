// SPDX-License-Identifier: Apache-2.0

package server

import (
	"errors"
	"log"
	"os"
	"syscall"

	"github.com/kubermatic-labs/sonic-operator/internal/switchlet"
)

// stopped ends the switchlet after startSwitchlet returned err. It does not
// return.
//
// For new object names the process starts again in place, as the same service
// with the same PID. If it ended and systemd started it again, the service
// would be down for a few seconds, just after ZTP wrote the bootstrap that led
// to the new names, and the ZTP script would report that the switchlet does not
// stay up.
func stopped(err error) {
	if errors.Is(err, switchlet.ErrObjectsRenamed) {
		log.Printf("switchlet: %v; starting again", err)
		err = errors.Join(err, restartInPlace())
	}
	log.Fatalf("switchlet stopped: %v", err)
}

// restartInPlace replaces the process with a new run of its own program and
// arguments. It returns only if that fails. The program is the one that runs
// now, also if its file was replaced meanwhile: whoever replaced it restarts the
// service. Open files, and the locks on them, are closed as at an exit.
func restartInPlace() error {
	return syscall.Exec("/proc/self/exe", os.Args, os.Environ())
}
