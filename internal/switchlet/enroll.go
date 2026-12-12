// SPDX-License-Identifier: Apache-2.0

package switchlet

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/kubermatic-labs/sonic-operator/internal/enrollment"
)

// LoadBootstrap reads and checks the bootstrap the generated ZTP script
// wrote. It holds a join token and public trust material only.
func LoadBootstrap(path string) (*enrollment.Bootstrap, error) {
	data, err := readPrivate(path)
	if err != nil {
		return nil, err
	}
	var b enrollment.Bootstrap
	d := json.NewDecoder(bytes.NewReader(data))
	if err := d.Decode(&b); err != nil {
		return nil, fmt.Errorf("bootstrap %s: %w", path, err)
	}
	if b.Switch == "" || b.Username == "" {
		return nil, fmt.Errorf("bootstrap %s names no switch or identity", path)
	}
	if err := enrollment.ValidateAPIServer(b.APIServer, []byte(b.APIServerCABundle)); err != nil {
		return nil, fmt.Errorf("bootstrap %s: %w", path, err)
	}
	return &b, nil
}

// EndpointOf returns the kube-apiserver endpoint of a bootstrap.
func EndpointOf(b *enrollment.Bootstrap) Endpoint {
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM([]byte(b.APIServerCABundle))
	return Endpoint{Server: b.APIServer, CA: pool}
}

// Device identifies the switch hardware the join token is bound to.
type Device struct {
	SerialNumber string
	MACAddress   string
}

// ErrEnrollmentRefused means the provisioning server refused the request
// for a reason the switch cannot fix by retrying with the same token: the
// window is closed, the token is spent, or a conflict was detected. An
// operator has to open a new window.
var ErrEnrollmentRefused = errors.New("enrollment refused")

// Enroller redeems the join token of a bootstrap for a client certificate.
type Enroller struct {
	HTTP *http.Client
	// Poll is the interval between certificate polls. Default 5s.
	Poll time.Duration
	// Logf logs progress.
	Logf func(format string, args ...any)
}

// Enroll sends a certificate request for key to the provisioning server
// with the bootstrap's join token and waits until the certificate is issued.
// It returns the PEM certificate chain.
func (e *Enroller) Enroll(ctx context.Context, b *enrollment.Bootstrap, dev Device, csrPEM []byte) ([]byte, error) {
	if b.JoinToken == "" || b.EnrollURL == "" || b.CertificateURL == "" {
		return nil, fmt.Errorf("%w: the bootstrap carries no join token or enrollment URL", ErrEnrollmentRefused)
	}
	body, err := json.Marshal(enrollment.EnrollRequest{Switch: b.Switch, Token: b.JoinToken, SerialNumber: dev.SerialNumber, MACAddress: dev.MACAddress, CertificateSigningRequest: string(csrPEM)})
	if err != nil {
		return nil, err
	}
	var resp enrollment.EnrollResponse
	status, raw, err := e.do(ctx, http.MethodPost, b.EnrollURL, body, &resp)
	if err != nil {
		return nil, err
	}
	switch status {
	case http.StatusCreated, http.StatusOK:
	case http.StatusForbidden, http.StatusConflict, http.StatusBadRequest:
		return nil, fmt.Errorf("%w: provisioning server answered %d: %s", ErrEnrollmentRefused, status, strings.TrimSpace(raw))
	default:
		return nil, fmt.Errorf("provisioning server answered %d: %s", status, strings.TrimSpace(raw))
	}
	if resp.Username != "" && resp.Username != b.Username {
		return nil, fmt.Errorf("provisioning server certifies %q, the bootstrap names %q", resp.Username, b.Username)
	}
	e.logf("enrollment request %s created for %s (approval %s); waiting for the certificate", resp.CertificateSigningRequestName, b.Username, resp.Approval)
	certURL := strings.TrimSuffix(b.CertificateURL, "/") + "/" + url.PathEscape(resp.CertificateSigningRequestName)
	poll := e.Poll
	if poll <= 0 {
		poll = 5 * time.Second
	}
	for {
		var cr enrollment.CertificateResponse
		status, raw, err := e.do(ctx, http.MethodGet, certURL, nil, &cr)
		switch {
		case err != nil:
			e.logf("polling the enrollment certificate: %v", err)
		case status == http.StatusOK && cr.Status == "Issued":
			return []byte(cr.Certificate), nil
		case status == http.StatusAccepted:
		case status == http.StatusForbidden:
			return nil, fmt.Errorf("%w: enrollment request %s is %s: %s", ErrEnrollmentRefused, resp.CertificateSigningRequestName, cr.Status, cr.Message)
		default:
			e.logf("polling the enrollment certificate: %d: %s", status, strings.TrimSpace(raw))
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(poll):
		}
	}
}

func (e *Enroller) do(ctx context.Context, method, target string, body []byte, out any) (int, string, error) {
	var r io.Reader
	if body != nil {
		r = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, r)
	if err != nil {
		return 0, "", err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	c := e.HTTP
	if c == nil {
		c = &http.Client{Timeout: 30 * time.Second}
	}
	resp, err := c.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return 0, "", err
	}
	if resp.StatusCode < 300 && out != nil {
		if err := json.Unmarshal(data, out); err != nil {
			return 0, "", fmt.Errorf("%s %s: %w", method, target, err)
		}
	} else if out != nil {
		_ = json.Unmarshal(data, out)
	}
	return resp.StatusCode, string(data), nil
}

func (e *Enroller) logf(format string, args ...any) {
	if e.Logf != nil {
		e.Logf(format, args...)
	}
}

// ReadDevice reads the serial number and MAC address the join token is bound
// to. Explicit values win; otherwise the MAC is read from macFile (for
// example /sys/class/net/eth0/address).
func ReadDevice(serial, mac, macFile string) (Device, error) {
	if mac == "" && macFile != "" {
		data, err := os.ReadFile(macFile)
		if err != nil {
			return Device{}, fmt.Errorf("read MAC address: %w", err)
		}
		mac = strings.TrimSpace(string(data))
	}
	if serial == "" || mac == "" {
		return Device{}, errors.New("the switch serial number and MAC address are required for enrollment")
	}
	return Device{SerialNumber: serial, MACAddress: mac}, nil
}
