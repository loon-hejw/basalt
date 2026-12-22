package serviceplane

import "testing"

func TestParseDNSQuestionName(t *testing.T) {
	// Minimal DNS header (12 bytes) + QNAME "demo-svc.default.svc.cluster.local."
	pkt := make([]byte, 12)
	for _, lbl := range []string{"demo-svc", "default", "svc", "cluster", "local"} {
		pkt = append(pkt, byte(len(lbl)))
		pkt = append(pkt, []byte(lbl)...)
	}
	pkt = append(pkt, 0, 0, 1, 0, 1) // root + QTYPE=A + QCLASS=IN
	got, ok := ParseDNSQuestionName(pkt)
	if !ok || got != "demo-svc.default.svc.cluster.local" {
		t.Fatalf("got=%q ok=%v", got, ok)
	}
}
