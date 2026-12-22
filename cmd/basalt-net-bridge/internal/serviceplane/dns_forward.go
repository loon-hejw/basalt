package serviceplane

import (
	"context"
	"errors"
	"net"
	"strings"
	"time"

	"github.com/hejw/basalt/cmd/basalt-net-bridge/internal/config"
)

// DNSForwarder is a zero-dependency UDP DNS stub forwarder that forwards
// queries matching *.<clusterDomain> to the cluster CoreDNS ClusterIP.
type DNSForwarder struct {
	cfg config.DNSForwardConfig
}

func NewDNSForwarder(cfg config.DNSForwardConfig) *DNSForwarder {
	return &DNSForwarder{cfg: cfg}
}

func (f *DNSForwarder) Run(ctx context.Context) error {
	if !f.cfg.Enabled {
		return nil
	}
	pc, err := net.ListenPacket("udp", f.cfg.ListenAddr)
	if err != nil {
		return err
	}
	go func() {
		<-ctx.Done()
		_ = pc.Close()
	}()
	upstream := net.JoinHostPort(f.cfg.CoreDNSClusterIP, "53")
	suffix := "." + strings.ToLower(strings.Trim(f.cfg.ClusterDomain, "."))
	buf := make([]byte, 4096)
	for {
		n, addr, err := pc.ReadFrom(buf)
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return nil
			}
			continue
		}
		pkt := append([]byte(nil), buf[:n]...)
		go f.handlePacket(pc, addr, pkt, upstream, suffix)
	}
}

func (f *DNSForwarder) handlePacket(pc net.PacketConn, client net.Addr, pkt []byte, upstream, suffix string) {
	qname, ok := ParseDNSQuestionName(pkt)
	if !ok || (!strings.HasSuffix(qname, suffix) && qname != strings.TrimPrefix(suffix, ".")) {
		// Return REFUSED (RCODE=5) for non-cluster domains.
		if len(pkt) >= 12 {
			resp := append([]byte(nil), pkt...)
			resp[2] |= 0x80
			resp[3] = (resp[3] & 0xF0) | 0x05
			_, _ = pc.WriteTo(resp, client)
		}
		return
	}
	conn, err := net.DialTimeout("udp", upstream, 2*time.Second)
	if err != nil {
		return
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := conn.Write(pkt); err != nil {
		return
	}
	resp := make([]byte, 4096)
	rn, err := conn.Read(resp)
	if err != nil {
		return
	}
	_, _ = pc.WriteTo(resp[:rn], client)
}

// ParseDNSQuestionName extracts the lowercase QNAME from a DNS wire packet.
func ParseDNSQuestionName(pkt []byte) (string, bool) {
	if len(pkt) < 13 {
		return "", false
	}
	pos := 12
	var labels []string
	for pos < len(pkt) {
		l := int(pkt[pos])
		pos++
		if l == 0 {
			return strings.ToLower(strings.Join(labels, ".")), len(labels) > 0
		}
		if l&0xC0 != 0 || pos+l > len(pkt) {
			return "", false
		}
		labels = append(labels, string(pkt[pos:pos+l]))
		pos += l
	}
	return "", false
}
