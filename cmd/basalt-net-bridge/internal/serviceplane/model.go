package serviceplane

import (
	"cmp"
	"net/netip"
	"slices"
	"strings"

	"github.com/hejw/basalt/cmd/basalt-net-bridge/internal/guard"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
)

type EndpointBackend struct {
	IP       netip.Addr
	Port     int32
	NodeName string
}

type ServicePort struct {
	Name, Protocol   string
	Port, TargetPort int32
	Backends         []EndpointBackend
}

type ServiceEndpoint struct {
	Namespace, Name string
	ClusterIP       netip.Addr
	Ports           []ServicePort
}

func BuildEndpoints(svcs []*corev1.Service, slicesList []*discoveryv1.EndpointSlice, g *guard.SafetyGuard) []ServiceEndpoint {
	bySvc := map[string][]*discoveryv1.EndpointSlice{}
	for _, es := range slicesList {
		if es.AddressType == discoveryv1.AddressTypeIPv4 {
			if svcName := es.Labels[discoveryv1.LabelServiceName]; svcName != "" {
				key := es.Namespace + "/" + svcName
				bySvc[key] = append(bySvc[key], es)
			}
		}
	}
	var out []ServiceEndpoint
	for _, svc := range svcs {
		if !g.AllowService(svc.Namespace, svc.Labels) || svc.Spec.ClusterIP == "" || svc.Spec.ClusterIP == corev1.ClusterIPNone {
			continue
		}
		cip, err := netip.ParseAddr(svc.Spec.ClusterIP)
		if err != nil || g.CheckServiceIP(cip) != nil {
			continue
		}
		epSlices := bySvc[svc.Namespace+"/"+svc.Name]
		ep := ServiceEndpoint{Namespace: svc.Namespace, Name: svc.Name, ClusterIP: cip}
		for _, sp := range svc.Spec.Ports {
			proto := cmp.Or(strings.ToUpper(string(sp.Protocol)), "TCP")
			if proto != "TCP" && proto != "UDP" {
				continue
			}
			ep.Ports = append(ep.Ports, ServicePort{
				Name: sp.Name, Protocol: proto, Port: sp.Port, Backends: collectBackends(sp, proto, epSlices),
			})
		}
		if len(ep.Ports) > 0 {
			out = append(out, ep)
		}
	}
	slices.SortFunc(out, func(a, b ServiceEndpoint) int {
		return cmp.Or(strings.Compare(a.Namespace, b.Namespace), strings.Compare(a.Name, b.Name))
	})
	return out
}

func collectBackends(sp corev1.ServicePort, wantProto string, epSlices []*discoveryv1.EndpointSlice) []EndpointBackend {
	seen := map[netip.Addr]bool{}
	var out []EndpointBackend
	for _, es := range epSlices {
		var targetPort int32
		for _, p := range es.Ports {
			if p.Port == nil {
				continue
			}
			pProto := "TCP"
			if p.Protocol != nil && *p.Protocol != "" {
				pProto = strings.ToUpper(string(*p.Protocol))
			}
			pName := ""
			if p.Name != nil {
				pName = *p.Name
			}
			if pProto == wantProto && (pName == sp.Name || (sp.Name == "" && len(es.Ports) == 1)) {
				targetPort = *p.Port
				break
			}
		}
		if targetPort <= 0 {
			continue
		}
		for _, ep := range es.Endpoints {
			if ep.Conditions.Ready != nil && !*ep.Conditions.Ready {
				continue
			}
			nodeName := ""
			if ep.NodeName != nil {
				nodeName = *ep.NodeName
			}
			for _, addrStr := range ep.Addresses {
				if ip, err := netip.ParseAddr(addrStr); err == nil && ip.Is4() && !seen[ip] {
					seen[ip] = true
					out = append(out, EndpointBackend{IP: ip, Port: targetPort, NodeName: nodeName})
				}
			}
		}
	}
	slices.SortFunc(out, func(a, b EndpointBackend) int { return a.IP.Compare(b.IP) })
	return out
}
