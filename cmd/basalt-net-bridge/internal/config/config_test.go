package config

import "testing"

func TestParseValidConfig(t *testing.T) {
	cfg, err := Parse([]byte(`
apiVersion: netbridge.basalt.io/v1alpha1
kind: BridgeConfig
virtualNode: { name: basalt-vnode-lb-1, publicIP: 10.216.8.11, returnCIDR: 10.42.254.0/25, returnIP: 10.42.254.1, registerNode: true }
cni: { driver: flannel-vxlan }
scope: { allowedPodCIDRs: ["10.42.0.0/16"], allowedServiceCIDRs: ["10.43.0.0/16"], allowedNamespaces: ["default", "prod"], serviceSelector: "expose.basalt.io/external-lb=true" }
servicePlane: { ipvs: { enabled: true } }
`))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.CNI.VXLAN.MTU != 1450 || cfg.ServicePlane.IPVS.DummyInterface != "kube-ipvs0" || cfg.Scope.RouteProtocol != 188 {
		t.Fatalf("defaults not applied: %+v", cfg)
	}
}

func TestParseRejectsUnsafeConfig(t *testing.T) {
	base := "virtualNode: { name: lb1, publicIP: 10.0.0.1, returnCIDR: 10.42.254.0/25, returnIP: 10.42.254.1 }\n"
	for _, tc := range []struct{ name, yaml string }{
		{"default_route_in_scope", base + `scope: { allowedPodCIDRs: ["0.0.0.0/0"] }`},
		{"return_ip_outside_cidr", "virtualNode: { name: lb1, publicIP: 10.0.0.1, returnCIDR: 10.42.254.0/25, returnIP: 10.42.254.200 }\nscope: { allowedPodCIDRs: [\"10.42.0.0/16\"] }"},
		{"unknown_driver", base + "cni: { driver: magic-cni }\nscope: { allowedPodCIDRs: [\"10.42.0.0/16\"] }"},
		{"reserved_route_protocol", base + `scope: { allowedPodCIDRs: ["10.42.0.0/16"], routeProtocol: 2 }`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Parse([]byte(tc.yaml)); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
		})
	}
}
