// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

// Command apiload produces and measures API load for the experiments
// 07-apf-scale.sh and 08-rbac-propagation.sh of the Kubernetes mechanics
// spike. It is made for throwaway clusters only: it needs the key of the
// cluster's client CA.
//
//	apiload setup    creates the objects, RBAC and client certificates of N switches
//	apiload switches runs N real switchlets (internal/switchlet) without a switch behind them
//	apiload observe  measures the priority level and the Lease renewals from outside
//	apiload rbac     measures how long RBAC changes take to reach each kube-apiserver
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"slices"
	"syscall"
	"time"

	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

const (
	namespace     = "sonic-switches"
	switchGroup   = "sonic-operator:switches"
	priorityLevel = "sonic-operator-switches"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	commands := map[string]func(context.Context, []string) error{"setup": setup, "switches": switches, "observe": observe, "rbac": rbacPropagation}
	if len(os.Args) < 2 || commands[os.Args[1]] == nil {
		fmt.Fprintln(os.Stderr, "usage: apiload setup|switches|observe|rbac [flags]")
		os.Exit(2)
	}
	if err := commands[os.Args[1]](ctx, os.Args[2:]); err != nil {
		fmt.Fprintln(os.Stderr, "apiload:", err)
		os.Exit(1)
	}
}

// adminConfig reads the kubeconfig that --kubeconfig names. There is no
// default on purpose: nothing here may reach a cluster by accident.
func adminConfig(path string) (*rest.Config, error) {
	if path == "" {
		return nil, errors.New("--kubeconfig is required")
	}
	cfg, err := clientcmd.BuildConfigFromFlags("", path)
	if err != nil {
		return nil, err
	}
	cfg.QPS = -1
	return cfg, nil
}

// switchName and switchUser name switch i.
func switchName(i int) string { return fmt.Sprintf("load-%04d", i) }
func switchUser(i int) string { return fmt.Sprintf("switch:%s:%012x:1", switchName(i), i) }

// quantiles are of measured values, not of histogram buckets.
type quantiles struct {
	N   int     `json:"n"`
	Min float64 `json:"min"`
	P50 float64 `json:"p50"`
	P90 float64 `json:"p90"`
	P99 float64 `json:"p99"`
	Max float64 `json:"max"`
}

func quantilesOf(v []float64) quantiles {
	if len(v) == 0 {
		return quantiles{}
	}
	s := slices.Sorted(slices.Values(v))
	at := func(q float64) float64 { return round(s[min(int(q*float64(len(s))), len(s)-1)]) }
	return quantiles{N: len(s), Min: round(s[0]), P50: at(0.5), P90: at(0.9), P99: at(0.99), Max: round(s[len(s)-1])}
}

func round(f float64) float64 { return float64(int64(f*1000+0.5*sign(f))) / 1000 }

func sign(f float64) float64 {
	if f < 0 {
		return -1
	}
	return 1
}

func millis(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }

func printJSON(v any) error { return json.NewEncoder(os.Stdout).Encode(v) }
