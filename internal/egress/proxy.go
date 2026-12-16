// Package egress implements the only Internet path available to a task.
package egress

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/hejw/basalt/internal/core/netutil"
	"github.com/hejw/basalt/internal/policy"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/singleflight"
)

var special = prefixes("0.0.0.0/8 10.0.0.0/8 100.64.0.0/10 127.0.0.0/8 169.254.0.0/16 172.16.0.0/12 192.0.0.0/24 192.0.2.0/24 192.88.99.0/24 192.168.0.0/16 198.18.0.0/15 198.51.100.0/24 203.0.113.0/24 224.0.0.0/4 240.0.0.0/4 2001::/23 2001:db8::/32 2002::/16 3fff::/20")
var v6Global = netip.MustParsePrefix("2000::/3")
var errDenied = errors.New("destination denied")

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

// Server owns the lifetime of HTTP and hijacked CONNECT requests.
type Server struct {
	*http.Server
	cancel context.CancelFunc
}

func NewServer(parent context.Context, policy *Policy) *Server {
	ctx, cancel := context.WithCancel(parent)
	return &Server{Server: &http.Server{Handler: policy, BaseContext: func(net.Listener) context.Context { return ctx },
		ReadHeaderTimeout: 8 * time.Second, MaxHeaderBytes: 32768}, cancel: cancel}
}

func (s *Server) Close() error {
	s.cancel()
	return s.Server.Close()
}

type Policy struct {
	Allowed        []string
	HTTPRules      []policy.HTTPRule
	Audit          func(AuditEvent)
	Provider       CredentialProvider
	broker         *broker
	Lookup         func(context.Context, string, string) ([]netip.Addr, error)
	InterfaceAddrs func() ([]net.Addr, error)
	queries        singleflight.Group
	once           sync.Once
	transport      *http.Transport
	Deny           []netip.Prefix
	Protected      []string
}

// Only concurrent lookups share a result. Each new dial rechecks protected endpoints.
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

// protectedNetworks snapshots the current interfaces and all protected endpoints for one dial.
func (p *Policy) protectedNetworks(ctx context.Context) ([]netip.Prefix, error) {
	deny := append([]netip.Prefix{}, p.Deny...)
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
	if !p.allows(host) {
		return nil, errDenied
	}
	if port != "80" && port != "443" {
		return nil, errDenied
	}
	for _, name := range p.Protected {
		if strings.EqualFold(strings.TrimSuffix(host, "."), strings.TrimSuffix(name, ".")) {
			return nil, errDenied
		}
	}
	// Resolve once and dial the approved IP, including for CONNECT. Never ask a
	// second resolver or an inherited upstream proxy to choose the destination.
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
	var last error = errors.New("no destination")
	for _, ip := range ips {
		c, e := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		if e == nil {
			return c, nil
		}
		last = e
	}
	return nil, last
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
		for _, k := range strings.Split(v, ",") {
			h.Del(strings.TrimSpace(k))
		}
	}
	for _, k := range []string{"Connection", "Proxy-Connection", "Proxy-Authorization", "Proxy-Authenticate", "Keep-Alive", "TE", "Trailer", "Transfer-Encoding", "Upgrade"} {
		h.Del(k)
	}
}

func (p *Policy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodConnect {
		if r.URL.Host != "" && !strings.EqualFold(r.URL.Host, r.Host) {
			proxyError(w, errDenied)
			return
		}
		host, port, e := net.SplitHostPort(r.Host)
		if e != nil || port != "443" {
			http.Error(w, "HTTPS port denied", 403)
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
		up, e := p.dial(r.Context(), "tcp", r.Host)
		if e != nil {
			proxyError(w, e)
			return
		}
		c, b, e := http.NewResponseController(w).Hijack()
		if e != nil {
			up.Close()
			return
		}
		_, e = b.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n")
		if e == nil {
			e = b.Flush()
		}
		if e != nil {
			c.Close()
			up.Close()
			return
		}
		stop := context.AfterFunc(r.Context(), func() { c.Close(); up.Close() })
		defer stop()
		if p.Allowed != nil {
			if e = forwardClientHello(r.Context(), host, c, b.Reader, up); e != nil {
				c.Close()
				up.Close()
				return
			}
		}
		if n := b.Reader.Buffered(); n > 0 {
			if _, e = io.CopyN(up, b.Reader, int64(n)); e != nil {
				c.Close()
				up.Close()
				return
			}
		}
		netutil.Relay(c, up)
		return
	}
	if r.URL.Scheme != "http" || r.URL.Host == "" || r.URL.User != nil || (r.URL.Port() != "" && r.URL.Port() != "80") {
		http.Error(w, "expected public HTTP URL", 403)
		return
	}
	urlHost := strings.TrimSuffix(strings.ToLower(r.URL.Host), ":80")
	headerHost := strings.TrimSuffix(strings.ToLower(r.Host), ":80")
	if strings.TrimSuffix(urlHost, ".") != strings.TrimSuffix(headerHost, ".") {
		proxyError(w, errDenied)
		return
	}
	if !p.allows(r.URL.Hostname()) {
		proxyError(w, errDenied)
		return
	}
	req := r.Clone(r.Context())
	req.Host = req.URL.Host
	req.RequestURI = ""
	clearHop(req.Header)
	p.roundTrip(w, req)
}
