package serviceplane

import (
	"context"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hejw/basalt/cmd/basalt-net-bridge/internal/config"
	"github.com/hejw/basalt/cmd/basalt-net-bridge/internal/guard"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type fakeIPVS struct {
	dummy    bool
	ips      map[netip.Addr]netip.Addr
	services map[ipvsServiceKey]map[ipvsBackendKey]bool
}

func (f *fakeIPVS) EnsureDummyInterface(string) error                              { f.dummy = true; return nil }
func (f *fakeIPVS) DeleteDummyInterface(string) error                              { f.dummy = false; return nil }
func (f *fakeIPVS) AddDummyIP(_ string, ip, src netip.Addr) error                  { f.ips[ip] = src; return nil }
func (f *fakeIPVS) DelDummyIP(_ string, ip netip.Addr) error                       { delete(f.ips, ip); return nil }
func (f *fakeIPVS) AddService(p string, ip netip.Addr, port int32, _ string) error { f.services[ipvsServiceKey{p, ip, port}] = map[ipvsBackendKey]bool{}; return nil }
func (f *fakeIPVS) DelService(p string, ip netip.Addr, port int32) error           { delete(f.services, ipvsServiceKey{p, ip, port}); return nil }
func (f *fakeIPVS) AddDest(p string, vip netip.Addr, vp int32, rip netip.Addr, rp int32, _ int) error {
	f.services[ipvsServiceKey{p, vip, vp}][ipvsBackendKey{rip, rp}] = true
	return nil
}
func (f *fakeIPVS) DelDest(p string, vip netip.Addr, vp int32, rip netip.Addr, rp int32) error {
	delete(f.services[ipvsServiceKey{p, vip, vp}], ipvsBackendKey{rip, rp})
	return nil
}

func TestBuildEndpointsAndIPVSIncrementalSync(t *testing.T) {
	g, err := guard.New(config.ScopeConfig{
		AllowedPodCIDRs: []string{"10.42.0.0/16"}, AllowedServiceCIDRs: []string{"10.43.0.0/16"},
		AllowedNamespaces: []string{"default"}, ServiceSelector: "expose.basalt.io/external-lb=true",
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	port8080, portName, readyTrue, readyFalse := int32(8080), "http", true, false
	svcs := []*corev1.Service{
		{ObjectMeta: metav1.ObjectMeta{Name: "demo-svc", Namespace: "default", Labels: map[string]string{"expose.basalt.io/external-lb": "true"}}, Spec: corev1.ServiceSpec{ClusterIP: "10.43.0.10", Ports: []corev1.ServicePort{{Name: "http", Port: 80, Protocol: corev1.ProtocolTCP}}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "sandbox-svc", Namespace: "agent-sandboxes", Labels: map[string]string{"expose.basalt.io/external-lb": "true"}}, Spec: corev1.ServiceSpec{ClusterIP: "10.43.0.99", Ports: []corev1.ServicePort{{Name: "http", Port: 80, Protocol: corev1.ProtocolTCP}}}},
	}
	epSlices := []*discoveryv1.EndpointSlice{{
		ObjectMeta:  metav1.ObjectMeta{Name: "demo-svc-1", Namespace: "default", Labels: map[string]string{discoveryv1.LabelServiceName: "demo-svc"}},
		AddressType: discoveryv1.AddressTypeIPv4,
		Ports:       []discoveryv1.EndpointPort{{Name: &portName, Port: &port8080}},
		Endpoints: []discoveryv1.Endpoint{
			{Addresses: []string{"10.42.1.10"}, Conditions: discoveryv1.EndpointConditions{Ready: &readyTrue}},
			{Addresses: []string{"10.42.1.11"}, Conditions: discoveryv1.EndpointConditions{Ready: &readyFalse}},
		},
	}}
	eps := BuildEndpoints(svcs, epSlices, g)
	if len(eps) != 1 || eps[0].Name != "demo-svc" || len(eps[0].Ports[0].Backends) != 1 {
		t.Fatalf("unexpected built endpoints: %+v", eps)
	}
	fake := &fakeIPVS{ips: map[netip.Addr]netip.Addr{}, services: map[ipvsServiceKey]map[ipvsBackendKey]bool{}}
	retIP, cip := netip.MustParseAddr("10.42.254.1"), netip.MustParseAddr("10.43.0.10")
	plane := NewIPVSPlane(config.IPVSConfig{Enabled: true, DummyInterface: "kube-ipvs0", Scheduler: "rr"}, retIP, fake)
	if err := plane.Sync(context.Background(), eps); err != nil {
		t.Fatal(err)
	}
	if !fake.dummy || fake.ips[cip] != retIP || len(fake.services[ipvsServiceKey{"TCP", cip, 80}]) != 1 {
		t.Fatalf("unexpected IPVS state after add: %+v", fake)
	}
	if err := plane.Sync(context.Background(), nil); err != nil || len(fake.services) != 0 || len(fake.ips) != 0 {
		t.Fatalf("expected empty IPVS state after removal: err=%v %+v", err, fake)
	}
	if err := plane.Cleanup(); err != nil || fake.dummy {
		t.Fatalf("Cleanup failed: err=%v dummy=%v", err, fake.dummy)
	}
}

func TestProxySyncRendersHAProxyAndNginx(t *testing.T) {
	eps := []ServiceEndpoint{{
		Namespace: "prod", Name: "web", ClusterIP: netip.MustParseAddr("10.43.0.10"),
		Ports: []ServicePort{{Protocol: "TCP", Port: 80, Backends: []EndpointBackend{{IP: netip.MustParseAddr("10.42.1.5"), Port: 8080}}}},
	}}
	out := filepath.Join(t.TempDir(), "upstreams.cfg")
	p := NewProxySyncPlane(config.ProxySyncConfig{Enabled: true, Backend: "haproxy", OutputPath: out})
	if err := p.Sync(context.Background(), eps); err != nil {
		t.Fatal(err)
	}
	if raw, err := os.ReadFile(out); err != nil || !strings.Contains(string(raw), "backend prod_web_80") || !strings.Contains(string(raw), "10.42.1.5:8080") {
		t.Fatalf("unexpected haproxy config: err=%v\n%s", err, raw)
	}
}

func TestParseDNSQuestionName(t *testing.T) {
	pkt := make([]byte, 12)
	for _, lbl := range []string{"demo-svc", "default", "svc", "cluster", "local"} {
		pkt = append(append(pkt, byte(len(lbl))), lbl...)
	}
	pkt = append(pkt, 0, 0, 1, 0, 1)
	if got, ok := ParseDNSQuestionName(pkt); !ok || got != "demo-svc.default.svc.cluster.local" {
		t.Fatalf("got=%q ok=%v", got, ok)
	}
}
