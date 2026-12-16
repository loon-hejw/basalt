package egress

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"sync"
	"time"

	"github.com/hejw/basalt/internal/policy"
)

type bufferedConn struct {
	net.Conn
	buf  *bufio.Reader
	done chan struct{}
	once sync.Once
}

func (c *bufferedConn) Read(p []byte) (int, error) { return c.buf.Read(p) }
func (c *bufferedConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(func() { close(c.done) })
	return err
}

type tunnelListener struct {
	conn     net.Conn
	done     chan struct{}
	accepted bool
}

func (l *tunnelListener) Accept() (net.Conn, error) {
	if l.accepted {
		<-l.done
		return nil, net.ErrClosed
	}
	l.accepted = true
	return l.conn, nil
}
func (l *tunnelListener) Close() error   { return l.conn.Close() }
func (l *tunnelListener) Addr() net.Addr { return l.conn.LocalAddr() }

func (p *Policy) allows(host string) bool {
	if p.Allowed == nil {
		return true
	}
	h, err := policy.Domain(host)
	return err == nil && slices.Contains(p.Allowed, h)
}
func (p *Policy) intercept(w http.ResponseWriter, r *http.Request, host string) {
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "CONNECT unavailable", 503)
		return
	}
	raw, buf, err := hj.Hijack()
	if err != nil {
		return
	}
	c := &bufferedConn{Conn: raw, buf: buf.Reader, done: make(chan struct{})}
	defer c.Close()
	stop := context.AfterFunc(r.Context(), func() { c.Close() })
	defer stop()
	if _, err = buf.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}
	if buf.Flush() != nil {
		return
	}
	secure := tls.Server(c, &tls.Config{MinVersion: tls.VersionTLS12, NextProtos: []string{"http/1.1"}, GetCertificate: func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
		sni, err := policy.Domain(hello.ServerName)
		if err != nil || sni != host {
			return nil, errors.New("TLS name does not match CONNECT")
		}
		return p.broker.leaves[host], nil
	}})
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	err = secure.HandshakeContext(ctx)
	cancel()
	if err != nil {
		return
	}
	server := http.Server{BaseContext: func(net.Listener) context.Context { return r.Context() }, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 32768, Handler: http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		dest := (&url.URL{Host: req.Host})
		h, err := policy.Domain(dest.Hostname())
		if err != nil || h != host || dest.Port() != "" && dest.Port() != "443" || req.URL.IsAbs() || req.Method == http.MethodConnect {
			http.Error(w, "credential destination denied", 403)
			return
		}
		up := req.Clone(req.Context())
		up.RequestURI = ""
		up.URL.Scheme = "https"
		up.URL.Host = host
		up.Host = host
		clearHop(up.Header)
		for _, binding := range p.broker.hosts[host] {
			binding.apply(up.Header)
		}
		p.roundTrip(w, up)
	})}
	_ = server.Serve(&tunnelListener{conn: secure, done: c.done})
}
func (p *Policy) roundTrip(w http.ResponseWriter, req *http.Request) {
	redact, l7Err := p.CheckL7(req.URL.Hostname(), req)
	if l7Err != nil {
		http.Error(w, "L7 policy denied", http.StatusForbidden)
		return
	}
	p.once.Do(func() {
		p.transport = &http.Transport{DialContext: p.dial, DisableKeepAlives: true, TLSHandshakeTimeout: 10 * time.Second, ResponseHeaderTimeout: 30 * time.Second}
	})
	resp, err := p.transport.RoundTrip(req)
	if err != nil {
		proxyError(w, err)
		return
	}
	defer resp.Body.Close()
	clearHop(resp.Header)
	for _, hdr := range redact {
		resp.Header.Del(hdr)
	}
	for k, vs := range resp.Header {
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

type clientHelloConn struct {
	net.Conn
	reader io.Reader
}

func (c *clientHelloConn) Read(b []byte) (int, error) { return c.reader.Read(b) }
func (*clientHelloConn) Write([]byte) (int, error)    { return 0, io.ErrClosedPipe }

// Let crypto/tls parse fragmented records. Replay only an accepted handshake.
func forwardClientHello(ctx context.Context, host string, c net.Conn, r *bufio.Reader, up net.Conn) error {
	var captured bytes.Buffer
	const maxHello = 64 << 10
	probe := &clientHelloConn{c, io.TeeReader(io.LimitReader(r, maxHello), &captured)}
	accepted := errors.New("validated client hello")
	conf := &tls.Config{MinVersion: tls.VersionTLS12, GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
		name, err := policy.Domain(hello.ServerName)
		if err != nil || name != host {
			return nil, errors.New("TLS destination differs from CONNECT")
		}
		return nil, accepted
	}}
	if err := c.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		return err
	}
	defer c.SetReadDeadline(time.Time{})
	if err := tls.Server(probe, conf).HandshakeContext(ctx); !errors.Is(err, accepted) {
		return errors.New("unverified TLS destination")
	}
	_, err := io.Copy(up, &captured)
	return err
}
