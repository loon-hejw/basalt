// Package egress implements the only Internet path available to a task.
package egress

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/hejw/basalt/internal/core/netutil"
	"github.com/hejw/basalt/internal/policy"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/singleflight"
)

var (
	special   = prefixes("0.0.0.0/8 10.0.0.0/8 100.64.0.0/10 127.0.0.0/8 169.254.0.0/16 172.16.0.0/12 192.0.0.0/24 192.0.2.0/24 192.88.99.0/24 192.168.0.0/16 198.18.0.0/15 198.51.100.0/24 203.0.113.0/24 224.0.0.0/4 240.0.0.0/4 2001::/23 2001:db8::/32 2002::/16 3fff::/20")
	v6Global  = netip.MustParsePrefix("2000::/3")
	errDenied = errors.New("destination denied")
)

func prefixes(s string) []netip.Prefix {
	var out []netip.Prefix
	for _, v := range strings.Fields(s) {
		out = append(out, netip.MustParsePrefix(v))
	}
	return out
}

func public(ip netip.Addr, deny []netip.Prefix) bool {
	ip = ip.Unmap()
	if !ip.IsGlobalUnicast() || (ip.Is6() && !v6Global.Contains(ip)) {
		return false
	}
	for _, ranges := range [][]netip.Prefix{special, deny} {
		for _, p := range ranges {
			if p.Contains(ip) {
				return false
			}
		}
	}
	return true
}

type Server struct {
	*http.Server
	cancel context.CancelFunc
}

func NewServer(parent context.Context, p *Policy) *Server {
	ctx, cancel := context.WithCancel(parent)
	return &Server{Server: &http.Server{Handler: p, BaseContext: func(net.Listener) context.Context { return ctx }, ReadHeaderTimeout: 8 * time.Second, MaxHeaderBytes: 32768}, cancel: cancel}
}

func (s *Server) Close() error { s.cancel(); return s.Server.Close() }

type UpstreamProxy struct {
	Scheme, Addr, Username, Password string
	Dial                             func(context.Context, string, string) (net.Conn, error)
}

type Policy struct {
	Allowed        []string
	HTTPRules      []policy.HTTPRule
	Audit          func(AuditEvent)
	Provider       CredentialProvider
	Upstream       *UpstreamProxy
	broker         *broker
	Lookup         func(context.Context, string, string) ([]netip.Addr, error)
	InterfaceAddrs func() ([]net.Addr, error)
	queries        singleflight.Group
	once           sync.Once
	transport      *http.Transport
	Deny           []netip.Prefix
	Protected      []string
}

func (p *Policy) allows(host string) bool {
	if p.Allowed == nil {
		return true
	}
	h, err := policy.Domain(host)
	return err == nil && slices.Contains(p.Allowed, h)
}

func (p *Policy) resolve(ctx context.Context, name string) ([]netip.Addr, error) {
	replies := p.queries.DoChan(name, func() (any, error) {
		lookup := p.Lookup
		if lookup == nil {
			lookup = net.DefaultResolver.LookupNetIP
		}
		query, cancel := context.WithTimeout(context.WithoutCancel(ctx), 12*time.Second)
		defer cancel()
		return lookup(query, "ip", name)
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case reply := <-replies:
		if reply.Err != nil {
			return nil, reply.Err
		}
		return reply.Val.([]netip.Addr), nil
	}
}

func (p *Policy) protectedNetworks(ctx context.Context) ([]netip.Prefix, error) {
	deny := slices.Clone(p.Deny)
	interfaces := p.InterfaceAddrs
	if interfaces == nil {
		interfaces = net.InterfaceAddrs
	}
	addrs, err := interfaces()
	if err != nil {
		return nil, err
	}
	for _, a := range addrs {
		if prefix, e := netip.ParsePrefix(a.String()); e == nil {
			deny = append(deny, prefix)
		}
	}
	endpoints := make([][]netip.Addr, len(p.Protected))
	group, ctx := errgroup.WithContext(ctx)
	for i, name := range p.Protected {
		group.Go(func() error {
			ips, err := p.resolve(ctx, name)
			if err != nil {
				return fmt.Errorf("resolve protected service %q: %w", name, err)
			}
			if len(ips) == 0 {
				return fmt.Errorf("protected service %q has no addresses", name)
			}
			endpoints[i] = ips
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		return nil, err
	}
	for _, ips := range endpoints {
		for _, ip := range ips {
			ip = ip.Unmap()
			deny = append(deny, netip.PrefixFrom(ip, ip.BitLen()))
		}
	}
	return deny, nil
}

func (p *Policy) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	if !p.allows(host) || (port != "80" && port != "443") {
		return nil, errDenied
	}
	for _, name := range p.Protected {
		if strings.EqualFold(strings.TrimSuffix(host, "."), strings.TrimSuffix(name, ".")) {
			return nil, errDenied
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	ips, err := p.resolve(ctx, host)
	if err != nil {
		return nil, err
	}
	deny, err := p.protectedNetworks(ctx)
	if err != nil {
		return nil, err
	}
	for _, ip := range ips {
		if !public(ip, deny) {
			return nil, errDenied
		}
	}
	if p.Upstream != nil {
		return dialViaUpstream(ctx, p.Upstream, net.JoinHostPort(host, port))
	}
	var last error = errors.New("no destination")
	for _, ip := range ips {
		if c, e := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, network, net.JoinHostPort(ip.String(), port)); e == nil {
			return c, nil
		} else {
			last = e
		}
	}
	return nil, last
}

func dialViaUpstream(ctx context.Context, up *UpstreamProxy, targetHostPort string) (net.Conn, error) {
	if up == nil || up.Addr == "" {
		return nil, errors.New("upstream proxy address is empty")
	}
	dialFn := up.Dial
	if dialFn == nil {
		dialFn = (&net.Dialer{Timeout: 5 * time.Second}).DialContext
	}
	conn, err := dialFn(ctx, "tcp", up.Addr)
	if err != nil {
		return nil, err
	}
	if strings.EqualFold(up.Scheme, "https") {
		host, _, _ := net.SplitHostPort(up.Addr)
		tlsConn := tls.Client(conn, &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12})
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			conn.Close()
			return nil, err
		}
		conn = tlsConn
	}
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	req := fmt.Sprintf("CONNECT %s HTTP/1.1\r\nHost: %s\r\n", targetHostPort, targetHostPort)
	if up.Username != "" || up.Password != "" {
		req += "Proxy-Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte(up.Username+":"+up.Password)) + "\r\n"
	}
	if _, err := io.WriteString(conn, req+"\r\n"); err != nil {
		conn.Close()
		return nil, err
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodConnect})
	if err != nil {
		conn.Close()
		return nil, err
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		conn.Close()
		return nil, fmt.Errorf("upstream proxy CONNECT %s: %s", targetHostPort, resp.Status)
	}
	_ = conn.SetDeadline(time.Time{})
	return conn, nil
}

func proxyError(w http.ResponseWriter, err error) {
	if errors.Is(err, errDenied) {
		http.Error(w, "destination denied", http.StatusForbidden)
		return
	}
	http.Error(w, "upstream connection failed", http.StatusBadGateway)
}

func clearHop(h http.Header) {
	for _, v := range h.Values("Connection") {
		for k := range strings.SplitSeq(v, ",") {
			h.Del(strings.TrimSpace(k))
		}
	}
	for _, k := range []string{"Connection", "Proxy-Connection", "Proxy-Authorization", "Proxy-Authenticate", "Keep-Alive", "TE", "Trailer", "Transfer-Encoding", "Upgrade"} {
		h.Del(k)
	}
}

func hijackConnect(w http.ResponseWriter) (net.Conn, *bufio.ReadWriter, error) {
	c, b, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return nil, nil, err
	}
	if _, err = b.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n"); err == nil {
		err = b.Flush()
	}
	if err != nil {
		c.Close()
		return nil, nil, err
	}
	return c, b, nil
}

func (p *Policy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodConnect {
		if r.URL.Host != "" && !strings.EqualFold(r.URL.Host, r.Host) {
			proxyError(w, errDenied)
			return
		}
		host, port, err := net.SplitHostPort(r.Host)
		if err != nil || port != "443" {
			http.Error(w, "HTTPS port denied", http.StatusForbidden)
			return
		}
		if !p.allows(host) {
			proxyError(w, errDenied)
			return
		}
		host = strings.ToLower(strings.TrimSuffix(host, "."))
		if p.broker != nil && p.broker.leaves[host] != nil {
			p.intercept(w, r, host)
			return
		}
		up, err := p.dial(r.Context(), "tcp", r.Host)
		if err != nil {
			proxyError(w, err)
			return
		}
		c, b, err := hijackConnect(w)
		if err != nil {
			up.Close()
			return
		}
		stop := context.AfterFunc(r.Context(), func() { c.Close(); up.Close() })
		defer stop()
		if p.Allowed != nil {
			if err := forwardClientHello(r.Context(), host, c, b.Reader, up); err != nil {
				c.Close()
				up.Close()
				return
			}
		}
		if n := b.Reader.Buffered(); n > 0 {
			if _, err := io.CopyN(up, b.Reader, int64(n)); err != nil {
				c.Close()
				up.Close()
				return
			}
		}
		netutil.Relay(c, up)
		return
	}
	if r.URL.Scheme != "http" || r.URL.Host == "" || r.URL.User != nil || (r.URL.Port() != "" && r.URL.Port() != "80") {
		http.Error(w, "expected public HTTP URL", http.StatusForbidden)
		return
	}
	norm := func(s string) string { return strings.TrimSuffix(strings.TrimSuffix(strings.ToLower(s), ":80"), ".") }
	if norm(r.URL.Host) != norm(r.Host) || !p.allows(r.URL.Hostname()) {
		proxyError(w, errDenied)
		return
	}
	req := r.Clone(r.Context())
	req.Host, req.RequestURI = req.URL.Host, ""
	clearHop(req.Header)
	p.roundTrip(w, req)
}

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

func (p *Policy) intercept(w http.ResponseWriter, r *http.Request, host string) {
	raw, buf, err := hijackConnect(w)
	if err != nil {
		http.Error(w, "CONNECT unavailable", http.StatusServiceUnavailable)
		return
	}
	c := &bufferedConn{Conn: raw, buf: buf.Reader, done: make(chan struct{})}
	defer c.Close()
	stop := context.AfterFunc(r.Context(), func() { c.Close() })
	defer stop()
	secure := tls.Server(c, &tls.Config{MinVersion: tls.VersionTLS12, NextProtos: []string{"http/1.1"}, GetCertificate: func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
		if sni, err := policy.Domain(hello.ServerName); err != nil || sni != host {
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
	server := http.Server{
		BaseContext:       func(net.Listener) context.Context { return r.Context() },
		ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 32768,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			dest := &url.URL{Host: req.Host}
			if h, err := policy.Domain(dest.Hostname()); err != nil || h != host || (dest.Port() != "" && dest.Port() != "443") || req.URL.IsAbs() || req.Method == http.MethodConnect {
				http.Error(w, "credential destination denied", http.StatusForbidden)
				return
			}
			up := req.Clone(req.Context())
			up.RequestURI, up.URL.Scheme, up.URL.Host, up.Host = "", "https", host, host
			clearHop(up.Header)
			for _, binding := range p.broker.hosts[host] {
				binding.apply(up.Header)
			}
			p.roundTrip(w, up)
		}),
	}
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

func forwardClientHello(ctx context.Context, host string, c net.Conn, r *bufio.Reader, up net.Conn) error {
	var captured bytes.Buffer
	probe := &clientHelloConn{c, io.TeeReader(io.LimitReader(r, 64<<10), &captured)}
	accepted := errors.New("validated client hello")
	conf := &tls.Config{MinVersion: tls.VersionTLS12, GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
		if name, err := policy.Domain(hello.ServerName); err != nil || name != host {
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
