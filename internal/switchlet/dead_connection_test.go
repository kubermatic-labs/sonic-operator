// SPDX-License-Identifier: Apache-2.0

package switchlet

import (
	"context"
	"io"
	"net"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

// lossyProxy forwards TCP connections to a server. drop makes it discard
// everything on the connections open then, without closing them, like a
// network that loses their packets silently. Later connections work.
type lossyProxy struct {
	ln     net.Listener
	target string
	// fromClient counts the bytes received from clients.
	fromClient atomic.Int64

	mu    sync.Mutex
	links []*proxyLink
}

type proxyLink struct {
	client, server net.Conn
	dropped        atomic.Bool
}

// behindLossyProxy returns the proxy and ep with the proxy's address.
func behindLossyProxy(t *testing.T, ep Endpoint) (*lossyProxy, Endpoint) {
	t.Helper()
	u, err := url.Parse(ep.Server)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &lossyProxy{ln: ln, target: u.Host}
	go p.accept()
	t.Cleanup(func() {
		_ = ln.Close()
		p.mu.Lock()
		defer p.mu.Unlock()
		for _, l := range p.links {
			_ = l.client.Close()
			_ = l.server.Close()
		}
	})
	u.Host = ln.Addr().String()
	ep.Server = u.String()
	return p, ep
}

func (p *lossyProxy) accept() {
	for {
		client, err := p.ln.Accept()
		if err != nil {
			return
		}
		server, err := net.Dial("tcp", p.target)
		if err != nil {
			_ = client.Close()
			continue
		}
		l := &proxyLink{client: client, server: server}
		p.mu.Lock()
		p.links = append(p.links, l)
		p.mu.Unlock()
		go l.copy(server, client, &p.fromClient)
		go l.copy(client, server, nil)
	}
}

func (l *proxyLink) copy(dst, src net.Conn, count *atomic.Int64) {
	buf := make([]byte, 32<<10)
	for {
		n, err := src.Read(buf)
		if count != nil {
			count.Add(int64(n))
		}
		if l.dropped.Load() {
			if err != nil {
				return
			}
			continue
		}
		if n > 0 {
			if _, werr := dst.Write(buf[:n]); werr != nil {
				err = werr
			}
		}
		if err != nil {
			_ = dst.Close()
			return
		}
	}
}

func (p *lossyProxy) drop() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, l := range p.links {
		l.dropped.Store(true)
	}
}

func (p *lossyProxy) connections() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.links)
}

// speedUpHealthCheck divides the times of the HTTP/2 health check that
// newTransport set. It must run before the first request.
func speedUpHealthCheck(k *kubeClients, by time.Duration) {
	if c := k.transport.HTTP2; c != nil {
		c.SendPingTimeout /= by
		c.PingTimeout /= by
	}
}

func deadConnectionFixture(t *testing.T) (*fakeAPI, *Credentials) {
	t.Helper()
	ca := newTestCA(t)
	creds, err := OpenCredentials(credentialDir(t))
	if err != nil {
		t.Fatal(err)
	}
	key, _ := creds.Key()
	now := time.Now()
	if err := creds.Install(ca.signRequest(t, mustCSR(t, key, testUser), now.Add(-time.Hour), now.Add(3*time.Hour)), testUser); err != nil {
		t.Fatal(err)
	}
	return newFakeAPI(t, ca, &api.SwitchConfig{TypeMeta: metav1.TypeMeta{Kind: "SwitchConfig", APIVersion: api.GroupVersion.String()},
		ObjectMeta: metav1.ObjectMeta{Name: "leaf1", Namespace: api.SwitchConfigNamespace, UID: "uid-1", Generation: 1, ResourceVersion: "7"},
		Spec:       api.SwitchConfigSpec{SchemaVersion: 1}}), creds
}

// After packets are lost silently, the connection stays open and nothing
// reports an error. The switchlet must notice it, drop the connection, and
// renew its Lease and watch again over a new one.
func TestSilentlyDroppedConnectionIsReplaced(t *testing.T) {
	f, creds := deadConnectionFixture(t)
	proxy, ep := behindLossyProxy(t, f.endpoint())
	s, err := New(Config{Endpoint: ep, Credentials: creds, Name: "leaf1", Username: testUser, Applier: &countingApplier{},
		RenewInterval: 50 * time.Millisecond, MinBackoff: 50 * time.Millisecond, RequestTimeout: time.Second, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	speedUpHealthCheck(s.clients, 20)
	ctx, cancel := context.WithCancel(t.Context())
	stopped := make(chan struct{})
	go func() { defer close(stopped); _ = s.Run(ctx) }()
	defer func() {
		cancel()
		<-stopped
	}()
	_, leaf := creds.Current()
	waitFor(t, "the switchlet watches and renews its Lease", func() bool {
		open, _, leases := f.counts(leaf)
		return open == 1 && leases > 0
	})

	proxy.drop()
	_, watches, leases := f.counts(leaf)
	waitFor(t, "the Lease is renewed and the watch opened over a new connection", func() bool {
		_, w, l := f.counts(leaf)
		return w > watches && l > leases+2
	})
	s.clients.conns.mu.Lock()
	defer s.clients.conns.mu.Unlock()
	if n := len(s.clients.conns.conns); n != 1 {
		t.Fatalf("%d connections are open; the dead one must be closed and forgotten", n)
	}
}

// openQuietWatch opens a watch that sends nothing after its response headers.
func openQuietWatch(t *testing.T, k *kubeClients) io.ReadCloser {
	t.Helper()
	stream, err := k.switchConfigs.Get().Namespace(api.SwitchConfigNamespace).Resource("switchconfigs").Param("watch", "true").Stream(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return stream
}

// The clients that probe, Confirm, Prove and Reachable build for one use
// have the same check, also with a timeout on the client.
func TestShortLivedClientsCheckTheirConnection(t *testing.T) {
	f, creds := deadConnectionFixture(t)
	proxy, ep := behindLossyProxy(t, f.endpoint())
	k, err := newKubeClients(ep, creds, 20*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer k.close()
	speedUpHealthCheck(k, 20)
	stream := openQuietWatch(t, k)
	defer func() { _ = stream.Close() }()
	proxy.drop()
	if _, err := io.ReadAll(stream); err == nil || !strings.Contains(err.Error(), "client connection lost") {
		t.Fatalf("reading from a dead connection ended with %v, want a lost connection", err)
	}
}

// A connection on which nothing happens is pinged and kept: a quiet watch is
// not a dead one.
func TestQuietWatchIsKept(t *testing.T) {
	f, creds := deadConnectionFixture(t)
	proxy, ep := behindLossyProxy(t, f.endpoint())
	k, err := newKubeClients(ep, creds, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer k.close()
	if k.transport.HTTP2 == nil {
		t.Fatal("the transport has no HTTP/2 health check")
	}
	// Only the interval is shortened, so that a slow test machine does not
	// miss an answer.
	k.transport.HTTP2.SendPingTimeout = 100 * time.Millisecond
	stream := openQuietWatch(t, k)
	defer func() { _ = stream.Close() }()
	ended := make(chan error, 1)
	go func() {
		_, err := io.ReadAll(stream)
		ended <- err
	}()
	before := proxy.fromClient.Load()
	select {
	case err := <-ended:
		t.Fatalf("the quiet watch ended: %v", err)
	case <-time.After(2 * time.Second):
	}
	// A ping frame has 17 bytes before encryption. About 20 are sent; the
	// frames that open the watch do not add up to 10.
	if n := proxy.fromClient.Load() - before; n < 10*17 {
		t.Fatalf("%d bytes were sent on the quiet connection, too few for the pings", n)
	}
	if n := proxy.connections(); n != 1 {
		t.Fatalf("%d connections were opened, want 1", n)
	}
}
