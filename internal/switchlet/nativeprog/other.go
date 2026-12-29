// SPDX-License-Identifier: Apache-2.0

//go:build !linux

package nativeprog

import (
	"context"
	"errors"
)

// The switchlet runs on Linux only. This file lets kubectl sonic, which reuses the
// switchlet's checks of a SwitchConfig, build on macOS: none of the emulated
// programs exists there.

// Kernel reads links, addresses, routes and rules.
type Kernel any

type netlinkKernel struct{}

func parseIP([]string) (runFunc, bool)   { return nil, false }
func parsePing([]string) (runFunc, bool) { return nil, false }

func icmpEcho(context.Context, PingRequest) error {
	return errors.New("ICMP echo is supported on Linux only")
}
