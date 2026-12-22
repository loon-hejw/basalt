package serviceplane

import (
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
	Name       string
	Protocol   string // "TCP" or "UDP"
	Port       int32
	TargetPort int32
	Backends   []EndpointBackend
}

type ServiceEndpoint struct {
	Namespace string
	Name      string
	ClusterIP netip.Addr
	Ports     []ServicePort
}

// BuildEndpoints filters Kubernetes Services through SafetyGuard and resolves
// ready IPv4 EndpointSlice backends into a deterministic list.
func BuildEndpoints(svcs []*corev1.Service, slicesList []*discoveryv1.EndpointSlice, g *guard.SafetyGuard) []ServiceEndpoint {
	bySvc := map[string][]*discoveryv1.EndpointSlice{}
	for _, es := range slicesList {
		if es.AddressType != discoveryv1.AddressTypeIPv4 {
			continue
		}
		svcName := es.Labels[discoveryv1.LabelServiceName]
		if svcName == "" {
			continue
		}
		key := es.Namespace + "/" + svcName
		bySvc[key] = append(bySvc[key], es)
	}

	var out []ServiceEndpoint
	for _, svc := range svcs {
		if !g.AllowService(svc.Namespace, svc.Labels) {
			continue
		}
		if svc.Spec.ClusterIP == "" || svc.Spec.ClusterIP == corev1.ClusterIPNone {
			continue
		}
		cip, err := netip.ParseAddr(svc.Spec.ClusterIP)
		if err != nil || g.CheckServiceIP(cip) != nil {
			continue
		}
		key := svc.Namespace + "/" + svc.Name
		epSlices := bySvc[key]
		ep := ServiceEndpoint{
			Namespace: svc.Namespace,
			Name:      svc.Name,
			ClusterIP: cip,
		}
		for _, sp := range svc.Spec.Ports {
			proto := strings.ToUpper(string(sp.Protocol))
			if proto == "" {
				proto = "TCP"
			}
			if proto != "TCP" && proto != "UDP" {
				continue
			}
			backends := collectBackends(sp, epSlices)
			ep.Ports = append(ep.Ports, ServicePort{
				Name:     sp.Name,
				Protocol: proto,
				Port:     sp.Port,
				Backends: backends,
			})
		}
		if len(ep.Ports) > 0 {
			out = append(out, ep)
		}
	}
	slices.SortFunc(out, func(a, b ServiceEndpoint) int {
		if c := strings.Compare(a.Namespace, b.Namespace); c != 0 {
			return c
		}
		return strings.Compare(a.Name, b.Name)
	})
	return out
}

func collectBackends(sp corev1.ServicePort, epSlices []*discoveryv1.EndpointSlice) []EndpointBackend {
	seen := map[string]bool{}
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
			wantProto := "TCP"
			if sp.Protocol != "" {
				wantProto = strings.ToUpper(string(sp.Protocol))
			}
			if pProto != wantProto {
				continue
			}
			pName := ""
			if p.Name != nil {
				pName = *p.Name
			}
			if pName == sp.Name || (sp.Name == "" && len(es.Ports) == 1) {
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
				ip, err := netip.ParseAddr(addrStr)
				if err != nil || !ip.Is4() {
					continue
				}
				k := ip.String()
				if seen[k] {
					continue
				}
				seen[k] = true
				out = append(out, EndpointBackend{IP: ip, Port: targetPort, NodeName: nodeName})
			}
		}
	}
	slices.SortFunc(out, func(a, b EndpointBackend) int {
		return a.IP.Compare(b.IP)
	})
	return out
}
