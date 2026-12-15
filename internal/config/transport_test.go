package config

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestNewTransport asserts NewTransport sets the TLS configuration it is
// given and the HTTP/2 health check, and returns a transport of its own on
// every call without touching http.DefaultTransport.
func TestNewTransport(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  *tls.Config
	}{
		{"a configuration is set as given", &tls.Config{ServerName: "keystone.example", MinVersion: tls.VersionTLS12}},
		{"an empty configuration is set as given", &tls.Config{}},
		{"nil stays nil, which means Go's defaults", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr := NewTransport(tc.cfg)

			if tr.TLSClientConfig != tc.cfg {
				t.Errorf("TLSClientConfig = %p, want %p", tr.TLSClientConfig, tc.cfg)
			}
			if tr.HTTP2 == nil || tr.HTTP2.SendPingTimeout != 15*time.Second || tr.HTTP2.PingTimeout != 15*time.Second {
				t.Errorf("HTTP2 = %+v, want SendPingTimeout and PingTimeout of 15s", tr.HTTP2)
			}
			if !tr.ForceAttemptHTTP2 {
				t.Error("ForceAttemptHTTP2 = false, want true")
			}
		})
	}

	t.Run("every call returns a transport of its own", func(t *testing.T) {
		def, ok := http.DefaultTransport.(*http.Transport)
		if !ok {
			t.Fatalf("http.DefaultTransport is a %T", http.DefaultTransport)
		}
		// The first Clone in a process runs net/http's one-time HTTP/2 setup
		// of http.DefaultTransport, which sets its TLSClientConfig. Run it
		// before the snapshot, so the comparison sees only what NewTransport
		// changes, whichever test ran first.
		_ = def.Clone()
		defHTTP2, defTLS := def.HTTP2, def.TLSClientConfig

		a, b := NewTransport(nil), NewTransport(nil)

		if a == b || a.HTTP2 == b.HTTP2 {
			t.Error("two calls share a transport or its HTTP2 config, want one each")
		}
		if a == def || b == def {
			t.Error("NewTransport returned http.DefaultTransport, want a clone")
		}
		if def.HTTP2 != defHTTP2 || def.TLSClientConfig != defTLS {
			t.Errorf("http.DefaultTransport HTTP2/TLSClientConfig = %p/%p, want them unchanged at %p/%p",
				def.HTTP2, def.TLSClientConfig, defHTTP2, defTLS)
		}
	})
}

// TestTransportHealthCheck runs the health check with intervals of 100 ms
// against an HTTP/2 server behind a silencingProxy: a peer that goes silent
// loses its connection, and a peer that answers slowly keeps it.
func TestTransportHealthCheck(t *testing.T) {
	t.Run("a silent peer loses its connection", func(t *testing.T) {
		started := make(chan struct{}, 1)
		release := make(chan struct{})
		mux := http.NewServeMux()
		mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") })
		mux.HandleFunc("/hang", func(http.ResponseWriter, *http.Request) {
			select {
			case started <- struct{}{}:
			default:
			}
			<-release
		})
		p, url, client := serveBehindSilencingProxy(t, mux)
		// Registered after the server's Close, so it runs first and Close
		// finds no handler still blocked.
		t.Cleanup(func() { close(release) })

		proto, err := get(t.Context(), client, url+"/")
		if err != nil {
			t.Fatalf("first GET /: %v", err)
		}
		if proto != "HTTP/2.0" {
			t.Fatalf("first GET / used %s, want HTTP/2.0", proto)
		}

		errc := make(chan error, 1)
		go func() {
			_, err := get(t.Context(), client, url+"/hang")
			errc <- err
		}()
		select {
		case <-started:
		case err := <-errc:
			t.Fatalf("GET /hang returned before its handler started: %v", err)
		}
		p.silence()

		err = <-errc
		if err == nil {
			t.Fatal("GET /hang succeeded on a silent connection, want an error")
		}
		if !strings.Contains(err.Error(), "http2: client connection lost") {
			t.Errorf("GET /hang error = %v, want it to contain %q", err, "http2: client connection lost")
		}
		if errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("GET /hang error = %v, want no deadline error", err)
		}

		if _, err := get(t.Context(), client, url+"/"); err != nil {
			t.Fatalf("GET / after the lost connection: %v", err)
		}
		if n := p.accepted(); n != 2 {
			t.Errorf("proxy accepted %d connections, want 2", n)
		}
	})

	t.Run("a slow live peer keeps its connection", func(t *testing.T) {
		mux := http.NewServeMux()
		// Three times both intervals together, so the client sends PINGs
		// while it waits.
		mux.HandleFunc("/slow", func(w http.ResponseWriter, _ *http.Request) {
			time.Sleep(600 * time.Millisecond)
			_, _ = io.WriteString(w, "ok")
		})
		p, url, client := serveBehindSilencingProxy(t, mux)

		for i := range 2 {
			if _, err := get(t.Context(), client, url+"/slow"); err != nil {
				t.Fatalf("GET /slow #%d: %v", i+1, err)
			}
		}
		if n := p.accepted(); n != 1 {
			t.Errorf("proxy accepted %d connections, want 1", n)
		}
	})
}

// serveBehindSilencingProxy starts h as an HTTP/2 server with TLS, puts a
// silencingProxy in front of it, and returns the proxy, the proxy's base URL
// and a client whose transport has a health check with intervals of 100 ms
// and trusts the server's certificate.
func serveBehindSilencingProxy(t *testing.T, h http.Handler) (*silencingProxy, string, *http.Client) {
	t.Helper()
	srv := httptest.NewUnstartedServer(h)
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)

	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	p := newSilencingProxy(t, srv.Listener.Addr().String())
	tr := newTransport(&tls.Config{RootCAs: pool}, 100*time.Millisecond, 100*time.Millisecond)
	return p, "https://" + p.ln.Addr().String(), &http.Client{Transport: tr}
}

// get sends a GET of url through c under a timeout of 10 s, reads the
// response body, and returns the response's protocol. A status other than
// 200 is an error.
func get(ctx context.Context, c *http.Client, url string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	resp, err := c.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("status %s", resp.Status)
	}
	return resp.Proto, nil
}

// silencingProxy is a TCP proxy on 127.0.0.1 in front of one server. It
// forwards every connection it accepts to the server and counts them. After
// silence, it forwards nothing more on the connections accepted so far, in
// either direction, and keeps them open, as a peer that vanished without a
// reset does. Connections accepted later are forwarded.
type silencingProxy struct {
	ln     net.Listener
	target string

	mu       sync.Mutex
	closed   bool
	conns    []net.Conn     // both ends of every connection, for close
	silenced []*atomic.Bool // one per accepted connection
}

// newSilencingProxy starts a silencingProxy in front of target, which a
// cleanup of t closes.
func newSilencingProxy(t *testing.T, target string) *silencingProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listening: %v", err)
	}
	p := &silencingProxy{ln: ln, target: target}
	t.Cleanup(p.close)
	go p.serve()
	return p
}

// serve accepts connections until the listener closes.
func (p *silencingProxy) serve() {
	for {
		c, err := p.ln.Accept()
		if err != nil {
			return
		}
		s, err := net.Dial("tcp", p.target)
		if err != nil {
			_ = c.Close()
			continue
		}
		silenced := new(atomic.Bool)
		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			_ = c.Close()
			_ = s.Close()
			return
		}
		p.conns = append(p.conns, c, s)
		p.silenced = append(p.silenced, silenced)
		p.mu.Unlock()
		go forward(s, c, silenced)
		go forward(c, s, silenced)
	}
}

// forward copies src to dst until a read or a write fails, and closes dst
// when the read fails. Once silenced is set, it drops what it reads and
// leaves both open.
func forward(dst, src net.Conn, silenced *atomic.Bool) {
	buf := make([]byte, 32<<10)
	for {
		n, err := src.Read(buf)
		if n > 0 && !silenced.Load() {
			if _, err := dst.Write(buf[:n]); err != nil {
				return
			}
		}
		if err != nil {
			if !silenced.Load() {
				_ = dst.Close()
			}
			return
		}
	}
}

// silence stops forwarding on every connection accepted so far.
func (p *silencingProxy) silence() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, s := range p.silenced {
		s.Store(true)
	}
}

// accepted is the number of connections the proxy accepted and forwarded.
func (p *silencingProxy) accepted() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.silenced)
}

// close closes the listener and every connection the proxy holds.
func (p *silencingProxy) close() {
	_ = p.ln.Close()
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
	for _, c := range p.conns {
		_ = c.Close()
	}
}
