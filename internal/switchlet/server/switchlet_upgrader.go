// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sync"
	"time"

	"github.com/kubermatic-labs/sonic-operator/internal/artifact"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet"
)

// switchletDownloadTimeout bounds the download of one release.
const switchletDownloadTimeout = 15 * time.Minute

// supervisorUpgrader is the switchlet.Upgrader of a switch with the artifact
// supervisor.
type supervisorUpgrader struct {
	root     string
	request  func(context.Context, artifact.SwitchletRequest) (*artifact.SwitchletState, error)
	watchdog func(context.Context, artifact.WatchdogRequest) (*artifact.WatchdogState, error)
	running  func() (string, error)
}

func newSupervisorUpgrader() *supervisorUpgrader {
	return &supervisorUpgrader{root: "/", request: artifact.RequestSwitchlet, watchdog: artifact.RequestWatchdog, running: sync.OnceValues(runningDigest)}
}

// runningDigest is the digest of the executable this process runs, also after
// the file was replaced.
func runningDigest() (string, error) {
	f, err := os.Open("/proc/self/exe")
	if err != nil {
		return "", fmt.Errorf("own executable: %w", err)
	}
	defer func() { _ = f.Close() }()
	sum := sha256.New()
	if _, err := io.Copy(sum, f); err != nil {
		return "", fmt.Errorf("own executable: %w", err)
	}
	return hex.EncodeToString(sum.Sum(nil)), nil
}

func (u *supervisorUpgrader) Running() (string, error) { return u.running() }

func upgradeState(s *artifact.SwitchletState, err error) (*switchlet.UpgradeState, error) {
	if err != nil {
		return nil, err
	}
	return &switchlet.UpgradeState{Enabled: s.Enabled, Owner: s.Owner, Generation: s.Generation, SHA256: s.SHA256, Phase: s.Phase, Reason: s.Reason, Attempt: s.Attempt, Settled: s.Settled, Final: s.Final}, nil
}

func (u *supervisorUpgrader) State(ctx context.Context) (*switchlet.UpgradeState, error) {
	return upgradeState(u.request(ctx, artifact.SwitchletRequest{}))
}

func (u *supervisorUpgrader) Install(ctx context.Context, r switchlet.UpgradeRequest) (*switchlet.UpgradeState, error) {
	return upgradeState(u.request(ctx, artifact.SwitchletRequest{Owner: r.Owner, Target: r.Target, Generation: r.Generation, SHA256: r.SHA256}))
}

func watchdogState(s *artifact.WatchdogState, err error) (*switchlet.WatchdogState, error) {
	if err != nil {
		return nil, err
	}
	return &switchlet.WatchdogState{Enabled: s.Enabled, Installed: s.Installed, Owner: s.Owner, Generation: s.Generation, SHA256: s.SHA256, Phase: s.Phase, Reason: s.Reason, Detail: s.Detail, Settled: s.Settled, Final: s.Final}, nil
}

func (u *supervisorUpgrader) WatchdogState(ctx context.Context) (*switchlet.WatchdogState, error) {
	s, err := u.watchdog(ctx, artifact.WatchdogRequest{})
	if errors.Is(err, artifact.ErrUnsupportedRequest) {
		// An older supervisor never has an upgrade of the watchdog in flight.
		return &switchlet.WatchdogState{Settled: true}, nil
	}
	return watchdogState(s, err)
}

func (u *supervisorUpgrader) InstallWatchdog(ctx context.Context, r switchlet.UpgradeRequest) (*switchlet.WatchdogState, error) {
	return watchdogState(u.watchdog(ctx, artifact.WatchdogRequest{Owner: r.Owner, Target: r.Target, Generation: r.Generation, SHA256: r.SHA256}))
}

func (u *supervisorUpgrader) Fetch(ctx context.Context, from, digest string) error {
	ctx, cancel := context.WithTimeout(ctx, switchletDownloadTimeout)
	defer cancel()
	err := artifact.StoreContent(ctx, u.root, digest, func(ctx context.Context, w io.Writer) error { return download(ctx, from, w) })
	if errors.Is(err, artifact.ErrDigestMismatch) {
		return switchlet.ErrUpgradeDigest
	}
	return err
}

const schemeHTTPS = "https"

// download writes the file at from to w. Its errors name the host only: path
// and query may hold a credential, and they end in the object's status.
func download(ctx context.Context, from string, w io.Writer) error {
	u, err := url.Parse(from)
	if err != nil || (u.Scheme != "http" && u.Scheme != schemeHTTPS) || u.Host == "" || u.User != nil {
		return errors.New("the release URL must be http or https without a user name")
	}
	transport := &http.Transport{Proxy: http.ProxyFromEnvironment, TLSHandshakeTimeout: 30 * time.Second, ResponseHeaderTimeout: time.Minute}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, CheckRedirect: func(r *http.Request, via []*http.Request) error {
		if len(via) >= 5 || (r.URL.Scheme != schemeHTTPS && (r.URL.Scheme != "http" || via[len(via)-1].URL.Scheme == schemeHTTPS)) {
			return errors.New("redirect refused")
		}
		return nil
	}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, from, nil)
	if err != nil {
		return errors.New("the release URL is invalid")
	}
	resp, err := client.Do(req)
	if err != nil {
		var failed *url.Error
		if errors.As(err, &failed) {
			err = failed.Err // url.Error prints the whole URL.
		}
		return fmt.Errorf("download from %s: %w", u.Host, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download from %s: HTTP status %d", u.Host, resp.StatusCode)
	}
	if _, err := io.Copy(w, resp.Body); err != nil {
		return fmt.Errorf("download from %s: %w", u.Host, err)
	}
	return nil
}
