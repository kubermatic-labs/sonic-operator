// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"log"
	"os"

	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/migration"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/releaseinfo"
	server "github.com/kubermatic-labs/sonic-operator/internal/switchlet/server"
	"github.com/kubermatic-labs/sonic-operator/internal/version"
)

func main() {
	if migration.Requested(os.Args) {
		os.Exit(migration.Main(context.Background(), os.Args[2:], os.Stdout, os.Stderr))
	}
	if releaseinfo.PrintRequested() || version.PrintRequested("sonic-operator-switchlet") {
		return
	}
	log.Printf("sonic-operator switchlet %s", version.Get())
	server.StartServer()
}
