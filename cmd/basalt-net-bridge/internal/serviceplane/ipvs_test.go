package serviceplane

import (
	"context"
	"net/netip"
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

func newFakeIPVS() *fakeIPVS {
	return &fakeIPVS{
		ips:      map[netip.Addr]netip.Addr{},
		services: map[ipvsServiceKey]map[ipvsBackendKey]bool{},
	}
}

func (f *fakeIPVS) EnsureDummyInterface(string) error { f.dummy = true; return nil }
func (f *fakeIPVS) AddDummyIP(_ string, ip, preferredSrc netip.Addr) error {
	f.ips[ip] = preferredSrc
	return nil
}
func (f *fakeIPVS) DelDummyIP(_ string, ip netip.Addr) error {
	delete(f.ips, ip)
	return nil
}
func (f *fakeIPVS) DeleteDummyInterface(string) error { f.dummy = false; return nil }
func (f *fakeIPVS) AddService(proto string, ip netip.Addr, port int32, _ string) error {
	f.services[ipvsServiceKey{proto, ip, port}] = map[ipvsBackendKey]bool{}
	return nil
}
func (f *fakeIPVS) DelService(proto string, ip netip.Addr, port int32) error {
	delete(f.services, ipvsServiceKey{proto, ip, port})
	return nil
}
func (f *fakeIPVS) AddDest(proto string, vip netip.Addr, vport int32, rip netip.Addr, rport int32, _ int) error {
	f.services[ipvsServiceKey{proto, vip, vport}][ipvsBackendKey{rip, rport}] = true
	return nil
}
func (f *fakeIPVS) DelDest(proto string, vip netip.Addr, vport int32, rip netip.Addr, rport int32) error {
	delete(f.services[ipvsServiceKey{proto, vip, vport}], ipvsBackendKey{rip, rport})
	return nil
}

func TestBuildEndpointsAndIPVSIncrementalSync(t *testing.T) {
	g, err := guard.New(config.ScopeConfig{
		AllowedPodCIDRs:     []string{"10.42.0.0/16"},
		AllowedServiceCIDRs: []string{"10.43.0.0/16"},
		AllowedNamespaces:   []string{"default"},
		ServiceSelector:     "expose.basalt.io/external-lb=true",
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	port8080 := int32(8080)
	portName := "http"
	readyTrue := true
	readyFalse := false

	svcs := []*corev1.Service{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "demo-svc", Namespace: "default", Labels: map[string]string{"expose.basalt.io/external-lb": "true"}},
			Spec:       corev1.ServiceSpec{ClusterIP: "10.43.0.10", Ports: []corev1.ServicePort{{Name: "http", Port: 80, Protocol: corev1.ProtocolTCP}}},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "sandbox-svc", Namespace: "agent-sandboxes", Labels: map[string]string{"expose.basalt.io/external-lb": "true"}},
			Spec:       corev1.ServiceSpec{ClusterIP: "10.43.0.99", Ports: []corev1.ServicePort{{Name: "http", Port: 80, Protocol: corev1.ProtocolTCP}}},
		},
	}
	slices := []*discoveryv1.EndpointSlice{
		{
			ObjectMeta:  metav1.ObjectMeta{Name: "demo-svc-1", Namespace: "default", Labels: map[string]string{discoveryv1.LabelServiceName: "demo-svc"}},
			AddressType: discoveryv1.AddressTypeIPv4,
			Ports:       []discoveryv1.EndpointPort{{Name: &portName, Port: &port8080}},
			Endpoints: []discoveryv1.Endpoint{
				{Addresses: []string{"10.42.1.10"}, Conditions: discoveryv1.EndpointConditions{Ready: &readyTrue}},
				{Addresses: []string{"10.42.1.11"}, Conditions: discoveryv1.EndpointConditions{Ready: &readyFalse}},
			},
		},
	}

	eps := BuildEndpoints(svcs, slices, g)
	if len(eps) != 1 || eps[0].Name != "demo-svc" || len(eps[0].Ports[0].Backends) != 1 {
		t.Fatalf("unexpected built endpoints: %+v", eps)
	}

	fake := newFakeIPVS()
	retIP := netip.MustParseAddr("10.42.254.1")
	plane := NewIPVSPlane(config.IPVSConfig{Enabled: true, DummyInterface: "kube-ipvs0", Scheduler: "rr"}, retIP, fake)
	if err := plane.Sync(context.Background(), eps); err != nil {
		t.Fatal(err)
	}
	cip := netip.MustParseAddr("10.43.0.10")
	if !fake.dummy || fake.ips[cip] != retIP || len(fake.services[ipvsServiceKey{"TCP", cip, 80}]) != 1 {
		t.Fatalf("unexpected IPVS state after add: %+v", fake)
	}
	if err := plane.Sync(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if len(fake.services) != 0 || len(fake.ips) != 0 {
		t.Fatalf("expected empty IPVS state after removal: %+v", fake)
	}
	if err := plane.Cleanup(); err != nil || fake.dummy {
		t.Fatalf("Cleanup failed: err=%v dummy=%v", err, fake.dummy)
	}
}
