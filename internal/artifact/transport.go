// SPDX-License-Identifier: Apache-2.0
package artifact

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

const SocketPath = "/run/sonic-operator-artifacts/supervisor.sock"
const MaxWireBytes = 180 << 20

func Decode(data []byte, out any) error {
	if len(data) > MaxWireBytes {
		return fmt.Errorf("artifact message too large")
	}
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return fmt.Errorf("artifact message must be an object")
	}
	if unambiguousJSON(data) != nil {
		return fmt.Errorf("invalid or ambiguous artifact message")
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(out); err != nil {
		return fmt.Errorf("invalid artifact message")
	}
	if d.Decode(new(any)) != io.EOF {
		return fmt.Errorf("trailing artifact message")
	}
	return nil
}

// unsupportedRequest is the answer to a path that the supervisor does not know,
// also of the supervisors before this one.
const unsupportedRequest = "unsupported request"

// ErrUnsupportedRequest says that the supervisor is older than the request.
var ErrUnsupportedRequest = errors.New("the artifact supervisor of this switch does not know this request; run ZTP again to install a newer one")

var supervisorAdmission = make(chan struct{}, 1)

func (e *Engine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	select {
	case supervisorAdmission <- struct{}{}:
		defer func() { <-supervisorAdmission }()
	default:
		http.Error(w, "artifact admission full", http.StatusTooManyRequests)
		return
	}
	if r.Method == http.MethodPost && r.URL.Path == switchletProofPath {
		e.serveSwitchlet(w, r)
		return
	}
	if r.Method == http.MethodPost && r.URL.Path == switchletUpgradePath {
		e.serveSwitchletRequest(w, r)
		return
	}
	if r.Method == http.MethodPost && r.URL.Path == watchdogUpgradePath {
		e.serveWatchdogRequest(w, r)
		return
	}
	http.Error(w, unsupportedRequest, http.StatusBadRequest)
}

// supervisorPost sends data to the supervisor's socket and returns its answer.
func supervisorPost(ctx context.Context, path string, data []byte) ([]byte, error) {
	return postTo(ctx, SocketPath, path, data)
}

func postTo(ctx context.Context, socket, path string, data []byte) ([]byte, error) {
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 90 * time.Second}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://supervisor"+path, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	response, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("external artifact supervisor unavailable")
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(response.Body, MaxReasonBytes+64))
		if response.StatusCode == http.StatusBadRequest && strings.TrimSpace(string(body)) == unsupportedRequest {
			return nil, ErrUnsupportedRequest
		}
		reason := SafeText(strings.TrimPrefix(strings.TrimSpace(string(body)), "artifact operation rejected: "))
		if reason == "" {
			reason = http.StatusText(response.StatusCode)
		}
		return nil, fmt.Errorf("external artifact supervisor rejected operation: %s", reason)
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("read supervisor response")
	}
	return raw, nil
}
