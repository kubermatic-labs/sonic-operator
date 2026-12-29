// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"crypto/x509"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"k8s.io/client-go/tools/metrics"
	"k8s.io/klog/v2"

	"github.com/kubermatic-labs/sonic-operator/internal/switchlet"
)

// switches runs real switchlets, so that watches, Lease renewals, retries and
// backoff are those of the product and not of a model. Only what is behind
// the switchlet is a stub (backend).
func switches(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("switches", flag.ExitOnError)
	server := fs.String("server", "", "https URL of kube-apiserver")
	caFile := fs.String("ca", "", "CA certificate of kube-apiserver")
	dir := fs.String("credentials", "", "credential directories written by setup")
	count := fs.Int("count", 500, "number of switches")
	spread := fs.Duration("spread", 10*time.Second, "start the switchlets evenly over this time; 0 starts all at once")
	report := fs.Duration("report", 10*time.Second, "how often to print what the clients saw")
	_ = fs.Parse(args)

	klog.LogToStderr(false)
	klog.SetOutput(io.Discard)
	ca, err := os.ReadFile(*caFile)
	if err != nil {
		return err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		return errors.New("--ca holds no certificate")
	}
	seen := &clientStats{}
	seen.reset()
	metrics.RequestResult, metrics.RequestRetry, metrics.RequestLatency = seen, seen, seen

	all := make([]*switchlet.Switchlet, 0, *count)
	for i := range *count {
		creds, err := switchlet.OpenCredentials(filepath.Join(*dir, switchName(i)))
		if err != nil {
			return err
		}
		b, err := newBackend(filepath.Join(*dir, switchName(i), "applied.json"))
		if err != nil {
			return err
		}
		s, err := switchlet.New(switchlet.Config{
			Endpoint: switchlet.Endpoint{Server: *server, CA: pool}, Credentials: creds, Name: switchName(i), Username: switchUser(i),
			Applier: b, Facts: b, Commander: b, Upgrader: b, DriverVersion: "apiload", Logf: seen.logf,
		})
		if err != nil {
			return err
		}
		b.switchlet = s
		all = append(all, s)
	}
	var wg sync.WaitGroup
	start := time.Now()
	for i, s := range all {
		wg.Go(func() {
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Until(start.Add(*spread * time.Duration(i) / time.Duration(*count)))):
			}
			if err := s.Run(ctx); err != nil && ctx.Err() == nil {
				log.Printf("%s stopped early: %v", switchName(i), err)
			}
		})
	}
	tick := time.NewTicker(*report)
	defer tick.Stop()
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
		case <-tick.C:
		}
		if err := printJSON(seen.reset()); err != nil {
			return err
		}
	}
	wg.Wait()
	return nil
}

// clientStats counts what the switchlets' API clients report.
type clientStats struct {
	mu      sync.Mutex
	results map[string]int
	retries map[string]int
	latency map[string][]float64
	logs    map[string]int
}

type clientReport struct {
	Time     time.Time            `json:"time"`
	Dials    int64                `json:"dialsTotal"`
	Requests map[string]int       `json:"requests"`
	Retries  map[string]int       `json:"retries,omitempty"`
	Latency  map[string]quantiles `json:"latencyMs"`
	Logs     map[string]int       `json:"logs,omitempty"`
}

func (c *clientStats) reset() clientReport {
	c.mu.Lock()
	defer c.mu.Unlock()
	r := clientReport{Time: time.Now(), Dials: switchlet.Dials(), Requests: c.results, Retries: c.retries, Latency: map[string]quantiles{}, Logs: c.logs}
	for k, v := range c.latency {
		r.Latency[k] = quantilesOf(v)
	}
	c.results, c.retries, c.latency, c.logs = map[string]int{}, map[string]int{}, map[string][]float64{}, map[string]int{}
	return r
}

// Increment counts one HTTP response or failed attempt.
func (c *clientStats) Increment(_ context.Context, code, method, _ string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.results[method+" "+code]++
}

// IncrementRetry counts one retry that client-go made on its own.
func (c *clientStats) IncrementRetry(_ context.Context, code, method, _ string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.retries[method+" "+code]++
}

// Observe records how long one request took, with the retries.
func (c *clientStats) Observe(_ context.Context, verb string, u url.URL, d time.Duration) {
	resource := u.Path
	if rest, ok := strings.CutPrefix(resource[strings.LastIndex(resource, "namespaces")+len("namespaces"):], "/{namespace}/"); ok {
		resource = strings.TrimSuffix(rest, "/{name}")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	k := verb + " " + resource
	c.latency[k] = append(c.latency[k], millis(d))
}

// logf counts the switchlets' log lines by their shape, without the switch.
func (c *clientStats) logf(format string, args ...any) {
	line := format
	if strings.HasPrefix(format, "renewing Lease") {
		line = fmt.Sprintf("renewing Lease: %.90s", strings.ReplaceAll(fmt.Sprint(args[len(args)-1]), fmt.Sprint(args[1]), "NAME"))
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.logs[line]++
}
