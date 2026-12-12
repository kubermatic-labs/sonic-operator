// SPDX-License-Identifier: Apache-2.0

package switchlet

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync/atomic"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

// Endpoint is where and how the switchlet reaches kube-apiserver.
type Endpoint struct {
	// Server is the https URL of kube-apiserver.
	Server string
	// CA verifies Server.
	CA *x509.CertPool
}

// kubeClients are the API clients of one connection pool. The client
// certificate is read from the credential store on every handshake, so a
// rotated certificate is used by every new connection.
type kubeClients struct {
	transport *http.Transport
	// switchConfigs is a REST client for sonic.k8c.io/v1alpha1.
	switchConfigs rest.Interface
	core          kubernetes.Interface
}

var scheme = runtime.NewScheme()

func init() {
	if err := api.AddToScheme(scheme); err != nil {
		panic(err)
	}
}

// dials counts TCP connections the switchlet opened to kube-apiserver. Tests
// use it to check that a confirmation opened a new one.
var dials atomic.Int64

// Dials returns how many connections the switchlet opened to kube-apiserver.
func Dials() int64 { return dials.Load() }

// newTransport returns a transport that presents the store's current client
// certificate and verifies kube-apiserver with ep.CA.
func newTransport(ep Endpoint, creds *Credentials) *http.Transport {
	dialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	return &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			c, err := dialer.DialContext(ctx, network, addr)
			if err == nil {
				dials.Add(1)
			}
			return c, err
		},
		TLSClientConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
			RootCAs:    ep.CA,
			GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
				cert, _ := creds.Current()
				if cert == nil {
					return nil, errors.New("no client certificate")
				}
				return cert, nil
			},
		},
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 0,
		IdleConnTimeout:       90 * time.Second,
		ForceAttemptHTTP2:     true,
		MaxIdleConnsPerHost:   2,
	}
}

// newKubeClients builds the clients of one new connection pool.
func newKubeClients(ep Endpoint, creds *Credentials, timeout time.Duration) (*kubeClients, error) {
	tr := newTransport(ep, creds)
	httpClient := &http.Client{Transport: tr, Timeout: timeout}
	cfg := &rest.Config{Host: ep.Server, UserAgent: "sonic-switchlet", QPS: 5, Burst: 10}
	sc := rest.CopyConfig(cfg)
	sc.GroupVersion = &api.GroupVersion
	sc.APIPath = "/apis"
	sc.ContentType = runtime.ContentTypeJSON
	sc.NegotiatedSerializer = serializer.NewCodecFactory(scheme).WithoutConversion()
	rc, err := rest.RESTClientForConfigAndClient(sc, httpClient)
	if err != nil {
		return nil, fmt.Errorf("SwitchConfig client: %w", err)
	}
	core, err := kubernetes.NewForConfigAndClient(cfg, httpClient)
	if err != nil {
		return nil, fmt.Errorf("core client: %w", err)
	}
	return &kubeClients{transport: tr, switchConfigs: rc, core: core}, nil
}

// close drops the pool's idle connections.
func (k *kubeClients) close() {
	if k != nil && k.transport != nil {
		k.transport.CloseIdleConnections()
	}
}
