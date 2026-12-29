// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

// leaseDuration is what the manager allows between two renewals it sees
// before it reports SwitchletConnected=False, LeaseExpired.
const leaseDuration = 40 * time.Second

// observe watches the Leases and samples kube-apiserver's metrics for a while
// and prints one JSON summary. If kube-apiserver goes away and comes back
// meanwhile, the summary also has the recovery.
func observe(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("observe", flag.ExitOnError)
	kubeconfig := fs.String("kubeconfig", "", "admin kubeconfig")
	label := fs.String("label", "", "name of this measurement")
	window := fs.Duration("window", 60*time.Second, "how long to measure")
	trace := fs.String("trace", "", "file for one JSON line per metrics sample")
	mark := fs.String("mark", "", "file whose modification time is when the switches could reach kube-apiserver again, for an outage that this client does not see")
	_ = fs.Parse(args)
	cfg, err := adminConfig(*kubeconfig)
	if err != nil {
		return err
	}
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, *window)
	defer cancel()
	l := &leaseLog{seen: map[string]*leaseHistory{}}
	m := &metricsLog{}
	if *trace != "" {
		if m.trace, err = os.Create(*trace); err != nil {
			return err
		}
		defer func() { _ = m.trace.Close() }()
	}
	start := time.Now()
	loadBefore := loadAverage()
	var wg sync.WaitGroup
	wg.Go(func() { l.run(ctx, cs) })
	wg.Go(func() { m.run(ctx, cs.Discovery().RESTClient()) })
	wg.Wait()
	end := time.Now()
	s := m.summary()
	s.Label, s.Start, s.Seconds = *label, start, round(end.Sub(start).Seconds())
	s.HostLoad = [2]string{loadBefore, loadAverage()}
	back := m.back
	if info, err := os.Stat(*mark); *mark != "" && err == nil {
		back = info.ModTime()
	}
	s.Leases = l.summary(end, back)
	return printJSON(s)
}

func loadAverage() string {
	data, _ := os.ReadFile("/proc/loadavg")
	return strings.Join(strings.Fields(string(data))[:1], "")
}

// leaseLog follows the Leases as the manager judges them: by when a change
// arrives, on this clock.
type leaseLog struct {
	mu   sync.Mutex
	seen map[string]*leaseHistory
}

type leaseHistory struct {
	renewTime time.Time
	changes   []time.Time
}

func (l *leaseLog) note(lease *coordinationv1.Lease, now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	h := l.seen[lease.Name]
	if h == nil {
		h = &leaseHistory{}
		l.seen[lease.Name] = h
		if lease.Spec.RenewTime != nil {
			h.renewTime = lease.Spec.RenewTime.Time
		}
		return
	}
	if lease.Spec.RenewTime != nil && !lease.Spec.RenewTime.Time.Equal(h.renewTime) {
		h.renewTime = lease.Spec.RenewTime.Time
		h.changes = append(h.changes, now)
	}
}

func (l *leaseLog) run(ctx context.Context, cs kubernetes.Interface) {
	leases := cs.CoordinationV1().Leases(namespace)
	for ctx.Err() == nil {
		// After an outage the list has renewals that no watch showed. They
		// count from now, a little late.
		list, err := leases.List(ctx, metav1.ListOptions{})
		if err != nil {
			pause(ctx, 100*time.Millisecond)
			continue
		}
		now := time.Now()
		for i := range list.Items {
			l.note(&list.Items[i], now)
		}
		w, err := leases.Watch(ctx, metav1.ListOptions{ResourceVersion: list.ResourceVersion})
		if err != nil {
			pause(ctx, 100*time.Millisecond)
			continue
		}
		for e := range w.ResultChan() {
			if lease, ok := e.Object.(*coordinationv1.Lease); ok {
				l.note(lease, time.Now())
			}
		}
	}
}

func pause(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

type leaseSummary struct {
	Leases int `json:"leases"`
	// GapSeconds are the times between two renewals of the same Lease.
	GapSeconds quantiles `json:"gapSeconds"`
	// Lapsed are the Leases with a gap above the lease duration, or whose
	// last renewal is longer ago at the end.
	Lapsed int `json:"lapsed"`
	// NeverRenewed changed at no time in the window.
	NeverRenewed int `json:"neverRenewed"`
	// RecoverySeconds are from the end of the outage to the first renewal.
	RecoverySeconds *quantiles `json:"recoverySeconds,omitempty"`
	NotRecovered    int        `json:"notRecovered,omitempty"`
	// LapsedAfterRecovery counts gaps that began after the first renewal
	// that followed the outage.
	LapsedAfterRecovery *int `json:"lapsedAfterRecovery,omitempty"`
}

func (l *leaseLog) summary(end, back time.Time) leaseSummary {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := leaseSummary{Leases: len(l.seen)}
	var gaps, recovery []float64
	again := 0
	for _, h := range l.seen {
		if len(h.changes) == 0 {
			out.NeverRenewed++
			continue
		}
		lapsed := end.Sub(h.changes[len(h.changes)-1]) > leaseDuration
		lapsedAgain := lapsed
		first := slices.IndexFunc(h.changes, func(t time.Time) bool { return t.After(back) })
		for i := 1; i < len(h.changes); i++ {
			gap := h.changes[i].Sub(h.changes[i-1])
			gaps = append(gaps, gap.Seconds())
			lapsed = lapsed || gap > leaseDuration
			lapsedAgain = lapsedAgain || (gap > leaseDuration && first >= 0 && i > first)
		}
		if lapsed {
			out.Lapsed++
		}
		if back.IsZero() {
			continue
		}
		if first < 0 {
			out.NotRecovered++
			continue
		}
		recovery = append(recovery, h.changes[first].Sub(back).Seconds())
		if lapsedAgain {
			again++
		}
	}
	out.GapSeconds = quantilesOf(gaps)
	if !back.IsZero() {
		q := quantilesOf(recovery)
		out.RecoverySeconds, out.LapsedAfterRecovery = &q, &again
	}
	return out
}

// metricsLog adds up kube-apiserver's counters between samples, also across a
// restart, which sets them back to zero.
type metricsLog struct {
	trace   *os.File
	last    map[string]float64
	sum     map[string]float64
	peak    map[string]float64
	latest  map[string]float64
	watched time.Duration
	lastAt  time.Time
	down    time.Time
	back    time.Time
}

// samplePattern matches the series this command needs.
var samplePattern = regexp.MustCompile(`^(process_cpu_seconds_total|` +
	`apiserver_longrunning_requests\{.*resource="switch(configs|commands|artifacts)".*|` +
	`apiserver_flowcontrol_(dispatched_requests_total|rejected_requests_total|nominal_limit_seats|current_executing_seats|current_inqueue_requests|` +
	`request_wait_duration_seconds_(bucket|sum|count)|request_execution_seconds_(sum|count)|work_estimated_seats_(sum|count))\{.*priority_level="` + priorityLevel + `".*) (\S+)$`)

func (m *metricsLog) run(ctx context.Context, c rest.Interface) {
	m.sum, m.peak = map[string]float64{}, map[string]float64{}
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		m.sample(ctx, c)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (m *metricsLog) sample(ctx context.Context, c rest.Interface) {
	reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	body, err := c.Get().AbsPath("/metrics").MaxRetries(0).Do(reqCtx).Raw()
	now := time.Now()
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		if m.down.IsZero() {
			m.down = now
		}
		m.back = time.Time{}
		return
	}
	if !m.down.IsZero() && m.back.IsZero() {
		m.back = now
	}
	cur := map[string]float64{}
	s := bufio.NewScanner(bytes.NewReader(body))
	s.Buffer(nil, 1<<20)
	for s.Scan() {
		if f := samplePattern.FindStringSubmatch(s.Text()); f != nil {
			v, err := strconv.ParseFloat(f[len(f)-1], 64)
			if err == nil {
				cur[f[1]] = v
			}
		}
	}
	for k, v := range cur {
		m.peak[k] = max(m.peak[k], v)
		if m.last == nil {
			continue
		}
		if d := v - m.last[k]; d >= 0 {
			m.sum[k] += d
		} else {
			m.sum[k] += v
		}
	}
	if m.last != nil {
		m.watched += now.Sub(m.lastAt)
	}
	m.last, m.latest, m.lastAt = cur, cur, now
	if m.trace != nil {
		data, _ := json.Marshal(map[string]any{"time": now, "metrics": cur})
		_, _ = fmt.Fprintf(m.trace, "%s\n", data)
	}
}

type summary struct {
	Label    string    `json:"label"`
	Start    time.Time `json:"start"`
	Seconds  float64   `json:"seconds"`
	HostLoad [2]string `json:"hostLoadBeforeAfter"`

	Seats float64 `json:"seats"`
	// DispatchedPerSecond counts what the level let through.
	DispatchedPerSecond float64 `json:"dispatchedPerSecond"`
	Dispatched          float64 `json:"dispatched"`
	// ExecutionMs is the mean time a dispatched request held its seats, by
	// type: regular requests, and the start of watches.
	ExecutionMs map[string]float64 `json:"executionMs"`
	Executed    map[string]float64 `json:"executed"`
	// SeatsInUse is the mean number of busy seats: the sum of the execution
	// times divided by the length of the window.
	SeatsInUse   float64            `json:"seatsInUse"`
	PeakSeats    float64            `json:"peakSeatsSampled"`
	PeakQueued   float64            `json:"peakQueuedSampled"`
	WaitMeanMs   float64            `json:"waitMeanMs"`
	WaitSlower   map[string]float64 `json:"waitLongerThanSeconds"`
	Rejected     map[string]float64 `json:"rejected"`
	Width        float64            `json:"meanSeatsPerRequest"`
	ServerCPU    float64            `json:"serverCPUCores"`
	WatchesEnd   float64            `json:"watchesAtEnd"`
	OutageSecond float64            `json:"outageSeconds,omitempty"`
	Leases       leaseSummary       `json:"leases"`
}

var (
	labelPattern  = regexp.MustCompile(`(\w+)="([^"]*)"`)
	errNoTimeSpan = errors.New("no two metrics samples")
)

// total adds the series of name whose labels match want, and by one label.
func total(series map[string]float64, name string, want map[string]string, by string) map[string]float64 {
	out := map[string]float64{}
series:
	for k, v := range series {
		if metric, _, _ := strings.Cut(k, "{"); metric != name {
			continue
		}
		labels := map[string]string{}
		for _, l := range labelPattern.FindAllStringSubmatch(k, -1) {
			labels[l[1]] = l[2]
		}
		for wk, wv := range want {
			if labels[wk] != wv {
				continue series
			}
		}
		out[labels[by]] += v
	}
	return out
}

func (m *metricsLog) summary() summary {
	const prefix = "apiserver_flowcontrol_"
	secs := m.watched.Seconds()
	one := func(series map[string]float64, name string, want map[string]string) float64 {
		return total(series, name, want, "")[""]
	}
	s := summary{ExecutionMs: map[string]float64{}, Executed: map[string]float64{}, WaitSlower: map[string]float64{}}
	if secs == 0 {
		fmt.Fprintln(os.Stderr, "apiload:", errNoTimeSpan)
		return s
	}
	s.Seats = one(m.latest, prefix+"nominal_limit_seats", nil)
	s.Dispatched = one(m.sum, prefix+"dispatched_requests_total", nil)
	s.DispatchedPerSecond = round(s.Dispatched / secs)
	held := total(m.sum, prefix+"request_execution_seconds_sum", nil, "type")
	for kind, n := range total(m.sum, prefix+"request_execution_seconds_count", nil, "type") {
		s.Executed[kind] = n
		s.SeatsInUse += held[kind] / secs
		if n > 0 {
			s.ExecutionMs[kind] = round(held[kind] * 1000 / n)
		}
	}
	s.SeatsInUse = round(s.SeatsInUse)
	s.PeakSeats = one(m.peak, prefix+"current_executing_seats", nil)
	s.PeakQueued = one(m.peak, prefix+"current_inqueue_requests", nil)
	waits := one(m.sum, prefix+"request_wait_duration_seconds_count", nil)
	if waits > 0 {
		s.WaitMeanMs = round(one(m.sum, prefix+"request_wait_duration_seconds_sum", nil) * 1000 / waits)
	}
	for le, n := range total(m.sum, prefix+"request_wait_duration_seconds_bucket", nil, "le") {
		if le != "+Inf" && waits > n {
			s.WaitSlower[le] = waits - n
		}
	}
	s.Rejected = total(m.sum, prefix+"rejected_requests_total", nil, "reason")
	if n := one(m.sum, prefix+"work_estimated_seats_count", nil); n > 0 {
		s.Width = round(one(m.sum, prefix+"work_estimated_seats_sum", nil) / n)
	}
	s.ServerCPU = round(m.sum["process_cpu_seconds_total"] / secs)
	s.WatchesEnd = one(m.latest, "apiserver_longrunning_requests", map[string]string{"verb": "WATCH"})
	if !m.down.IsZero() && !m.back.IsZero() {
		s.OutageSecond = round(m.back.Sub(m.down).Seconds())
	}
	return s
}
