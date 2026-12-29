// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

const (
	probeName = "rbac-probe"
	probeUser = "switch:rbac-probe:00000000abcd:1"
	// settle is how long every replica must keep its answer before a round
	// counts as done.
	settle = 300 * time.Millisecond
)

// replica is one kube-apiserver, reached at its own address.
type replica struct {
	name  string
	admin *kubernetes.Clientset
	probe *http.Client
	url   string
}

// probeResult is one request of the switch.
type probeResult struct {
	sent, received time.Time
	code           int
}

// rbacPropagation creates and deletes the RoleBinding of one switch identity
// and asks every kube-apiserver, at its own address, for the switch's Lease
// as that identity all the while.
func rbacPropagation(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("rbac", flag.ExitOnError)
	kubeconfig := fs.String("kubeconfig", "", "admin kubeconfig")
	servers := fs.String("servers", "", "comma-separated NAME=URL of every kube-apiserver, not of the load balancer")
	caCert := fs.String("ca-cert", "", "client CA certificate of the cluster")
	caKey := fs.String("ca-key", "", "client CA key of the cluster")
	rounds := fs.Int("rounds", 200, "rounds of one grant and one revocation")
	churn := fs.Int("churn", 0, "other RoleBindings that this many workers create and delete meanwhile")
	stall := fs.String("stall", "", "stall mode: command that cuts the last server off from etcd changes; the revocation is written after it")
	resume := fs.String("resume", "", "stall mode: command that undoes --stall")
	stallFor := fs.Duration("stall-for", 20*time.Second, "stall mode: time between --stall and --resume")
	label := fs.String("label", "", "name of this measurement")
	_ = fs.Parse(args)

	cfg, err := adminConfig(*kubeconfig)
	if err != nil {
		return err
	}
	ca, err := loadCA(*caCert, *caKey)
	if err != nil {
		return err
	}
	certPEM, keyPEM, err := clientCertificate(ca, probeUser)
	if err != nil {
		return err
	}
	var replicas []*replica
	for s := range strings.SplitSeq(*servers, ",") {
		name, url, ok := strings.Cut(s, "=")
		if !ok {
			return errors.New("--servers wants NAME=URL,NAME=URL")
		}
		r, err := newReplica(cfg, name, url, certPEM, keyPEM)
		if err != nil {
			return err
		}
		replicas = append(replicas, r)
	}
	if err := prepareProbe(ctx, replicas[0].admin); err != nil {
		return err
	}
	if *stall != "" {
		return stalledRevocation(ctx, replicas, *label, *rounds, *stall, *resume, *stallFor)
	}

	churnCtx, stopChurn := context.WithCancel(ctx)
	var wg sync.WaitGroup
	var churned atomic.Int64
	for i := range *churn {
		wg.Go(func() { churnBindings(churnCtx, replicas[i%len(replicas)].admin, i, &churned) })
	}
	start := time.Now()
	out := propagation{Label: *label, Rounds: *rounds, HostLoad: [2]string{loadAverage()}, Results: map[string]*propagationResult{}}
	var firstErr error
	for i := range *rounds {
		for _, grant := range []bool{true, false} {
			if firstErr = out.round(ctx, replicas, i, grant); firstErr != nil {
				break
			}
		}
		if firstErr != nil {
			break
		}
	}
	stopChurn()
	wg.Wait()
	out.HostLoad[1] = loadAverage()
	out.ChurnPerSecond = round(float64(churned.Load()) / time.Since(start).Seconds())
	for _, r := range out.Results {
		r.AfterResponse, r.SinceRequest, r.LastOldAnswer = quantilesOf(r.afterResponse), quantilesOf(r.sinceRequest), quantilesOf(r.lastOld)
	}
	return errors.Join(firstErr, printJSON(out))
}

func newReplica(admin *rest.Config, name, url string, certPEM, keyPEM []byte) (*replica, error) {
	cfg := rest.CopyConfig(admin)
	cfg.Host = url
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	probe := &rest.Config{Host: url, TLSClientConfig: rest.TLSClientConfig{CAData: admin.CAData, CertData: certPEM, KeyData: keyPEM}}
	tlsConfig, err := rest.TLSConfigFor(probe)
	if err != nil {
		return nil, err
	}
	tlsConfig.MinVersion = tls.VersionTLS12
	return &replica{name: name, admin: cs, url: url + "/apis/coordination.k8s.io/v1/namespaces/" + namespace + "/leases/" + probeName,
		probe: &http.Client{Transport: &http.Transport{TLSClientConfig: tlsConfig, ForceAttemptHTTP2: true}, Timeout: 10 * time.Second}}, nil
}

// prepareProbe creates the Lease and the Role, and leaves no RoleBinding.
func prepareProbe(ctx context.Context, cs kubernetes.Interface) error {
	meta := metav1.ObjectMeta{Name: probeName, Namespace: namespace}
	if _, err := cs.CoordinationV1().Leases(namespace).Create(ctx, &coordinationv1.Lease{ObjectMeta: meta}, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		return err
	}
	if _, err := cs.RbacV1().Roles(namespace).Create(ctx, &rbacv1.Role{ObjectMeta: meta, Rules: switchRules(probeName)}, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		return err
	}
	if err := revoke(ctx, cs); err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	time.Sleep(time.Second)
	return nil
}

func binding(name, user string) *rbacv1.RoleBinding {
	return &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Subjects: []rbacv1.Subject{{APIGroup: rbacv1.GroupName, Kind: rbacv1.UserKind, Name: user}},
		RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: probeName}}
}

func grantProbe(ctx context.Context, cs kubernetes.Interface) error {
	_, err := cs.RbacV1().RoleBindings(namespace).Create(ctx, binding(probeName, probeUser), metav1.CreateOptions{})
	return err
}

func revoke(ctx context.Context, cs kubernetes.Interface) error {
	return cs.RbacV1().RoleBindings(namespace).Delete(ctx, probeName, metav1.DeleteOptions{})
}

// ask sends one request of the switch.
func (r *replica) ask(ctx context.Context, query string) (probeResult, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.url+query, nil)
	if err != nil {
		return probeResult{}, err
	}
	p := probeResult{sent: time.Now()}
	resp, err := r.probe.Do(req)
	p.received = time.Now()
	if err != nil {
		return p, err
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	p.code = resp.StatusCode
	return p, nil
}

type propagation struct {
	Label          string                        `json:"label"`
	Rounds         int                           `json:"rounds"`
	HostLoad       [2]string                     `json:"hostLoadBeforeAfter"`
	ChurnPerSecond float64                       `json:"otherBindingWritesPerSecond"`
	Results        map[string]*propagationResult `json:"milliseconds"`
}

// propagationResult has times in milliseconds. A change took effect at a
// replica between LastOldAnswer and AfterResponse.
type propagationResult struct {
	// AfterResponse is from the response to the write until the first
	// answer that follows the change was received. It is negative when the
	// replica followed the change before the writer had its response.
	AfterResponse quantiles `json:"firstNewAnswerAfterWriteResponse"`
	// SinceRequest is the same from when the write was sent.
	SinceRequest quantiles `json:"firstNewAnswerAfterWriteRequest"`
	// LastOldAnswer is from the response to the write until the last request
	// that still got the old answer was sent.
	LastOldAnswer quantiles `json:"lastOldAnswerSentAfterWriteResponse"`
	// WentBack counts rounds in which the old answer came once more after
	// the first new one.
	WentBack int `json:"wentBack"`

	afterResponse, sinceRequest, lastOld []float64
}

// round makes one change and measures it at every replica. The writer goes
// round the replicas, so that the replica that wrote is measured as well as
// the others.
func (p *propagation) round(ctx context.Context, replicas []*replica, i int, grant bool) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	writer := replicas[i%len(replicas)]
	want, action, write := http.StatusForbidden, "revoke", revoke
	if grant {
		want, action, write = http.StatusOK, "grant", grantProbe
	}
	results := make([][]probeResult, len(replicas))
	errs := make([]error, len(replicas)+1)
	var written atomic.Int64
	var wg sync.WaitGroup
	for n, r := range replicas {
		wg.Go(func() {
			var since time.Time
			for ctx.Err() == nil {
				a, err := r.ask(ctx, "")
				if err != nil {
					errs[n] = fmt.Errorf("%s: %w", r.name, err)
					return
				}
				results[n] = append(results[n], a)
				switch {
				case a.code != want:
					since = time.Time{}
				case since.IsZero():
					since = a.received
				case written.Load() != 0 && a.received.Sub(since) > settle:
					return
				}
			}
			errs[n] = fmt.Errorf("%s did not follow the %s: %w", r.name, action, ctx.Err())
		})
	}
	time.Sleep(20 * time.Millisecond)
	sent := time.Now()
	err := write(ctx, writer.admin)
	answered := time.Now()
	written.Store(1)
	if err != nil {
		cancel()
	}
	errs[len(replicas)] = err
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("round %d, %s: %w", i, action, err)
	}
	for n, r := range replicas {
		key := action + "/other-replica"
		if r == writer {
			key = action + "/writing-replica"
		}
		res := p.Results[key]
		if res == nil {
			res = &propagationResult{}
			p.Results[key] = res
		}
		var first, lastOld *probeResult
		for k := range results[n] {
			switch a := &results[n][k]; {
			case a.code == want && first == nil:
				first = a
			case a.code != want:
				if first != nil {
					res.WentBack++
				}
				lastOld = a
			}
		}
		if lastOld == nil {
			return fmt.Errorf("round %d, %s: %s gave no old answer", i, action, r.name)
		}
		res.afterResponse = append(res.afterResponse, millis(first.received.Sub(answered)))
		res.sinceRequest = append(res.sinceRequest, millis(first.received.Sub(sent)))
		res.lastOld = append(res.lastOld, millis(lastOld.sent.Sub(answered)))
	}
	return nil
}

// churnBindings creates and deletes other bindings, as when the access of
// many switches is granted or revoked at once.
func churnBindings(ctx context.Context, cs kubernetes.Interface, worker int, count *atomic.Int64) {
	name := fmt.Sprintf("churn-%d", worker)
	for ctx.Err() == nil {
		if _, err := cs.RbacV1().RoleBindings(namespace).Create(ctx, binding(name, "switch:"+name+":00000000abce:1"), metav1.CreateOptions{}); err == nil {
			count.Add(1)
		}
		if err := cs.RbacV1().RoleBindings(namespace).Delete(context.WithoutCancel(ctx), name, metav1.DeleteOptions{}); err == nil {
			count.Add(1)
		}
	}
}

type stallResult struct {
	Label string `json:"label"`
	Round int    `json:"round"`
	// Cached and Fresh are the answers of the cut-off replica to a read from
	// its cache (resourceVersion=0) and to a normal read while it was cut off
	// and the revocation was already written.
	Cached map[string]int `json:"cachedReadsWhileCutOff"`
	Fresh  map[string]int `json:"normalReadsWhileCutOff"`
	Ready  map[string]int `json:"readyzWhileCutOff"`
	// Others is when the last of the other replicas denied, after the
	// response to the write.
	OthersMs float64 `json:"otherReplicasDeniedAfterMs"`
	// StaleSeconds is from the response to the write to the last cached read
	// that was still allowed; AfterResumeMs from --resume to the first denial.
	StaleSeconds  float64 `json:"lastAllowedSecondsAfterWrite"`
	AfterResumeMs float64 `json:"firstDenialMsAfterResume"`
}

// stalledRevocation writes a revocation while the last replica gets no
// changes from etcd.
func stalledRevocation(ctx context.Context, replicas []*replica, label string, rounds int, stall, resume string, stallFor time.Duration) error {
	cut, others := replicas[len(replicas)-1], replicas[:len(replicas)-1]
	command := func(c string) error {
		out, err := exec.CommandContext(context.WithoutCancel(ctx), "sh", "-c", c).CombinedOutput()
		if err != nil {
			return fmt.Errorf("%s: %w: %s", c, err, out)
		}
		return nil
	}
	for i := range rounds {
		if err := retryWrite(ctx, others[0].admin, grantProbe, apierrors.IsAlreadyExists); err != nil {
			return err
		}
		if err := waitFor(ctx, replicas, http.StatusOK); err != nil {
			return err
		}
		if err := command(stall); err != nil {
			return errors.Join(err, command(resume))
		}
		stalledAt := time.Now()
		res := stallResult{Label: label, Round: i, Cached: map[string]int{}, Fresh: map[string]int{}, Ready: map[string]int{}}
		err := retryWrite(ctx, others[0].admin, revoke, apierrors.IsNotFound)
		written := time.Now()
		if err == nil {
			err = waitFor(ctx, others, http.StatusForbidden)
		}
		res.OthersMs = round(millis(time.Since(written)))
		var lastAllowed time.Time
		for err == nil && time.Since(stalledAt) < stallFor {
			if a, askErr := cut.ask(ctx, "?resourceVersion=0"); note(res.Cached, a, askErr) == http.StatusOK {
				lastAllowed = a.sent
			}
			short, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
			a, askErr := cut.ask(short, "")
			note(res.Fresh, a, askErr)
			var code int
			readyErr := cut.admin.Discovery().RESTClient().Get().AbsPath("/readyz").MaxRetries(0).Do(short).StatusCode(&code).Error()
			note(res.Ready, probeResult{code: code}, readyErr)
			cancel()
			time.Sleep(200 * time.Millisecond)
		}
		resumedAt := time.Now()
		if err := errors.Join(err, command(resume)); err != nil {
			return err
		}
		for {
			a, err := cut.ask(ctx, "?resourceVersion=0")
			if err == nil && a.code == http.StatusForbidden {
				res.AfterResumeMs = round(millis(a.received.Sub(resumedAt)))
				break
			}
			if err == nil && a.code == http.StatusOK {
				lastAllowed = a.sent
			}
			if time.Since(resumedAt) > time.Minute {
				return errors.New("the replica did not follow the revocation within a minute after --resume")
			}
			time.Sleep(time.Millisecond)
		}
		if !lastAllowed.IsZero() {
			res.StaleSeconds = round(lastAllowed.Sub(written).Seconds())
		}
		if err := printJSON(res); err != nil {
			return err
		}
		time.Sleep(5 * time.Second)
	}
	return nil
}

func note(counts map[string]int, a probeResult, err error) int {
	if a.code != 0 {
		counts[fmt.Sprint(a.code)]++
	} else if err != nil {
		counts["no answer"]++
	}
	return a.code
}

// retryWrite repeats a write through an etcd leader election. done says that
// an earlier attempt went through although it returned an error.
func retryWrite(ctx context.Context, cs kubernetes.Interface, write func(context.Context, kubernetes.Interface) error, done func(error) bool) error {
	var err error
	for range 60 {
		attempt, cancel := context.WithTimeout(ctx, 5*time.Second)
		err = write(attempt, cs)
		cancel()
		if err == nil || done(err) {
			return nil
		}
		pause(ctx, 100*time.Millisecond)
	}
	return err
}

func waitFor(ctx context.Context, replicas []*replica, code int) error {
	deadline := time.Now().Add(30 * time.Second)
	for _, r := range replicas {
		for {
			a, err := r.ask(ctx, "")
			if err == nil && a.code == code {
				break
			}
			if time.Now().After(deadline) {
				return fmt.Errorf("%s: no answer %d within 30s (last %d, %v)", r.name, code, a.code, err)
			}
			pause(ctx, time.Millisecond)
		}
	}
	return nil
}
