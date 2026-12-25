package slb

import (
	"fmt"
	"os"
	"path/filepath"
)

// InitOptions configures a generated Basalt SLB deployment bundle.
type InitOptions struct {
	VIP          string
	Interface    string
	VNodeName    string
	PublicIP     string
	ReturnCIDR   string
	ReturnIP     string
	CNIDriver    string
	Kubeconfig   string
	HealthAddr   string
	PodCIDR      string
	ServiceCIDR  string
	OutDir       string
	Force        bool
}

func (o *InitOptions) setDefaults() {
	if o.VIP == "" {
		o.VIP = "10.216.8.88"
	}
	if o.Interface == "" {
		o.Interface = "eth0"
	}
	if o.VNodeName == "" {
		o.VNodeName = "basalt-slb-1"
	}
	if o.PublicIP == "" {
		o.PublicIP = "10.216.8.11"
	}
	if o.ReturnCIDR == "" {
		o.ReturnCIDR = "10.42.254.0/25"
	}
	if o.ReturnIP == "" {
		o.ReturnIP = "10.42.254.1"
	}
	if o.CNIDriver == "" {
		o.CNIDriver = "auto"
	}
	if o.Kubeconfig == "" {
		o.Kubeconfig = "/etc/basalt-slb/kubeconfig"
	}
	if o.HealthAddr == "" {
		o.HealthAddr = "127.0.0.1:19090"
	}
	if o.PodCIDR == "" {
		o.PodCIDR = "10.42.0.0/16"
	}
	if o.ServiceCIDR == "" {
		o.ServiceCIDR = "10.43.0.0/16"
	}
	if o.OutDir == "" {
		o.OutDir = "./slb-bundle"
	}
}

// GenerateBundle writes a consistent set of SLB configuration, Keepalived, HAProxy, RBAC, and systemd files.
func GenerateBundle(opts InitOptions) ([]string, error) {
	opts.setDefaults()
	if err := os.MkdirAll(opts.OutDir, 0755); err != nil {
		return nil, err
	}
	files := map[string]string{
		"slb.yaml": fmt.Sprintf(`apiVersion: basalt.io/v1alpha1
kind: NetBridgeConfig

cluster:
  kubeconfig: %s
  resyncPeriod: 30s

virtualNode:
  name: %s
  publicIP: %s
  returnCIDR: %s
  returnIP: %s
  registerNode: true
  heartbeatInterval: 30s

cni:
  driver: %s
  vxlan:
    interface: flannel.1
    vni: 1
    port: 8472
    mtu: 1450
  ipip:
    interface: tunl0
    mtu: 1480
  bgp:
    localASN: 64512
    clusterASN: 64512
    holdTime: 9
    keepaliveTime: 3
    birdConfigPath: /etc/bird/bird.conf
    birdReloadCmd: "birdc configure"
  wireguard:
    interface: wg-basalt0
    listenPort: 51820
    privateKeyFile: /etc/basalt-slb/wg.key
    mtu: 1420

scope:
  allowedPodCIDRs:
    - %s
  allowedServiceCIDRs:
    - %s
  allowedNamespaces:
    - default
    - prod
  serviceSelector: "expose.basalt.io/external-lb=true"
  routeProtocol: 188

servicePlane:
  ipvs:
    enabled: true
    dummyInterface: kube-ipvs0
    scheduler: rr
  proxySync:
    enabled: true
    backend: haproxy
    outputPath: /etc/haproxy/upstreams.cfg
    reloadCmd: ""
  dnsForward:
    enabled: false
    listenAddr: 127.0.0.1:10053
    clusterDomain: cluster.local
    coreDNSClusterIP: 10.43.0.10

health:
  listenAddr: %s
`, opts.Kubeconfig, opts.VNodeName, opts.PublicIP, opts.ReturnCIDR, opts.ReturnIP, opts.CNIDriver, opts.PodCIDR, opts.ServiceCIDR, opts.HealthAddr),

		"keepalived.conf": fmt.Sprintf(`vrrp_script chk_basalt_slb {
    script "/usr/bin/curl -sf http://%s/healthz >/dev/null"
    interval 2
    fall 2
    rise 2
}

vrrp_instance VI_BASALT_SLB {
    state MASTER
    interface %s
    virtual_router_id 88
    priority 100
    advert_int 1
    authentication {
        auth_type PASS
        auth_pass basalt88
    }
    virtual_ipaddress {
        %s/32 dev %s
    }
    track_script {
        chk_basalt_slb
    }
}
`, opts.HealthAddr, opts.Interface, opts.VIP, opts.Interface),

		"haproxy.cfg": fmt.Sprintf(`global
    maxconn 65536
    log stdout format raw local0

defaults
    mode http
    timeout connect 5s
    timeout client  60s
    timeout server  60s
    option httplog

frontend slb_http
    bind %s:80
    default_backend k8s_service_pool

backend k8s_service_pool
    balance roundrobin
    # Populated via local IPVS ClusterIP or /etc/haproxy/upstreams.cfg
    server example-svc 10.43.0.100:80 check
`, opts.VIP),

		"rbac.yaml": `apiVersion: v1
kind: ServiceAccount
metadata:
  name: basalt-slb
  namespace: kube-system
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: basalt-slb
rules:
  - apiGroups: [""]
    resources: ["nodes", "services"]
    verbs: ["get", "list", "watch", "create", "update", "patch", "delete"]
  - apiGroups: ["discovery.k8s.io"]
    resources: ["endpointslices"]
    verbs: ["get", "list", "watch"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: basalt-slb
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: basalt-slb
subjects:
  - kind: ServiceAccount
    name: basalt-slb
    namespace: kube-system
`,

		"networkpolicy-isolate-sandboxes.yaml": fmt.Sprintf(`apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: isolate-agent-sandboxes-from-slb
  namespace: agent-sandboxes
spec:
  podSelector: {}
  policyTypes: ["Ingress"]
  ingress:
    - from:
        - ipBlock:
            cidr: 0.0.0.0/0
            except:
              - %s
`, opts.ReturnCIDR),

		"basalt-slb.service": `[Unit]
Description=Basalt SLB Virtual Kubernetes Network Node
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
ExecStart=/usr/local/bin/basalt-slb serve --config /etc/basalt-slb/slb.yaml
Restart=on-failure
RestartSec=3s
AmbientCapabilities=CAP_NET_ADMIN CAP_NET_RAW
CapabilityBoundingSet=CAP_NET_ADMIN CAP_NET_RAW

[Install]
WantedBy=multi-user.target
`,
	}

	written := make([]string, 0, len(files))
	for _, name := range []string{"slb.yaml", "keepalived.conf", "haproxy.cfg", "rbac.yaml", "networkpolicy-isolate-sandboxes.yaml", "basalt-slb.service"} {
		full := filepath.Join(opts.OutDir, name)
		if !opts.Force {
			if _, err := os.Stat(full); err == nil {
				return nil, fmt.Errorf("%s already exists (use --force to overwrite)", full)
			}
		}
		if err := os.WriteFile(full, []byte(files[name]), 0644); err != nil {
			return nil, err
		}
		written = append(written, full)
	}
	return written, nil
}
