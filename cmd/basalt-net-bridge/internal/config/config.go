package config

import (
	"errors"
	"fmt"
	"net/netip"
	"os"
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
	"k8s.io/apimachinery/pkg/labels"
)

var validDrivers = []string{
	"auto",
	"flannel-vxlan",
	"flannel-hostgw",
	"calico-vxlan",
	"calico-ipip",
	"bgp-bird",
	"cilium-external",
	"kubeovn-gateway",
	"wireguard",
}

type Config struct {
	APIVersion   string             `yaml:"apiVersion"`
	Kind         string             `yaml:"kind"`
	Cluster      ClusterConfig      `yaml:"cluster"`
	VirtualNode  VirtualNodeConfig  `yaml:"virtualNode"`
	CNI          CNIConfig          `yaml:"cni"`
	Scope        ScopeConfig        `yaml:"scope"`
	ServicePlane ServicePlaneConfig `yaml:"servicePlane"`
	Health       HealthConfig       `yaml:"health"`
}

type ClusterConfig struct {
	Kubeconfig   string        `yaml:"kubeconfig"`
	ResyncPeriod time.Duration `yaml:"resyncPeriod"`
}

type VirtualNodeConfig struct {
	Name              string        `yaml:"name"`
	PublicIP          string        `yaml:"publicIP"`
	ReturnCIDR        string        `yaml:"returnCIDR"`
	ReturnIP          string        `yaml:"returnIP"`
	RegisterNode      bool          `yaml:"registerNode"`
	HeartbeatInterval time.Duration `yaml:"heartbeatInterval"`
}

type CNIConfig struct {
	Driver    string          `yaml:"driver"`
	VXLAN     VXLANConfig     `yaml:"vxlan"`
	IPIP      IPIPConfig      `yaml:"ipip"`
	BGP       BGPConfig       `yaml:"bgp"`
	WireGuard WireGuardConfig `yaml:"wireguard"`
}

type VXLANConfig struct {
	Interface string `yaml:"interface"`
	VNI       int    `yaml:"vni"`
	Port      int    `yaml:"port"`
	MTU       int    `yaml:"mtu"`
}

type IPIPConfig struct {
	Interface string `yaml:"interface"`
	MTU       int    `yaml:"mtu"`
}

type BGPConfig struct {
	LocalASN       uint32 `yaml:"localASN"`
	ClusterASN     uint32 `yaml:"clusterASN"`
	Password       string `yaml:"password"`
	HoldTime       int    `yaml:"holdTime"`
	KeepaliveTime  int    `yaml:"keepaliveTime"`
	BirdConfigPath string `yaml:"birdConfigPath"`
	BirdReloadCmd  string `yaml:"birdReloadCmd"`
}

type WireGuardPeerConfig struct {
	PublicKey           string   `yaml:"publicKey"`
	Endpoint            string   `yaml:"endpoint"`
	AllowedIPs          []string `yaml:"allowedIPs"`
	PersistentKeepalive int      `yaml:"persistentKeepalive"`
}

type WireGuardConfig struct {
	Interface      string                `yaml:"interface"`
	PrivateKeyFile string                `yaml:"privateKeyFile"`
	ListenPort     int                   `yaml:"listenPort"`
	MTU            int                   `yaml:"mtu"`
	Peers          []WireGuardPeerConfig `yaml:"peers"`
}

type ScopeConfig struct {
	AllowedPodCIDRs     []string `yaml:"allowedPodCIDRs"`
	AllowedServiceCIDRs []string `yaml:"allowedServiceCIDRs"`
	AllowedNamespaces   []string `yaml:"allowedNamespaces"`
	ServiceSelector     string   `yaml:"serviceSelector"`
	RouteProtocol       int      `yaml:"routeProtocol"`
}

type ServicePlaneConfig struct {
	IPVS       IPVSConfig       `yaml:"ipvs"`
	ProxySync  ProxySyncConfig  `yaml:"proxySync"`
	DNSForward DNSForwardConfig `yaml:"dnsForward"`
}

type IPVSConfig struct {
	Enabled             bool   `yaml:"enabled"`
	DummyInterface      string `yaml:"dummyInterface"`
	Scheduler           string `yaml:"scheduler"`
	GracefulDrainWeight int    `yaml:"gracefulDrainWeight"`
}

type ProxySyncConfig struct {
	Enabled    bool   `yaml:"enabled"`
	Backend    string `yaml:"backend"` // haproxy | nginx
	OutputPath string `yaml:"outputPath"`
	ReloadCmd  string `yaml:"reloadCmd"`
}

type DNSForwardConfig struct {
	Enabled          bool   `yaml:"enabled"`
	ListenAddr       string `yaml:"listenAddr"`
	ClusterDomain    string `yaml:"clusterDomain"`
	CoreDNSClusterIP string `yaml:"coreDNSClusterIP"`
}

type HealthConfig struct {
	ListenAddr string `yaml:"listenAddr"`
}

func Load(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return Parse(raw)
}

func Parse(raw []byte) (*Config, error) {
	var cfg Config
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("parse config yaml: %w", err)
	}
	cfg.ApplyDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

func (c *Config) ApplyDefaults() {
	if c.Cluster.ResyncPeriod <= 0 {
		c.Cluster.ResyncPeriod = 30 * time.Second
	}
	if c.VirtualNode.HeartbeatInterval <= 0 {
		c.VirtualNode.HeartbeatInterval = 30 * time.Second
	}
	if c.CNI.Driver == "" {
		c.CNI.Driver = "auto"
	}
	if c.CNI.VXLAN.MTU <= 0 {
		c.CNI.VXLAN.MTU = 1450
	}
	if c.CNI.IPIP.Interface == "" {
		c.CNI.IPIP.Interface = "tunl0"
	}
	if c.CNI.IPIP.MTU <= 0 {
		c.CNI.IPIP.MTU = 1480
	}
	if c.CNI.BGP.HoldTime <= 0 {
		c.CNI.BGP.HoldTime = 9
	}
	if c.CNI.BGP.KeepaliveTime <= 0 {
		c.CNI.BGP.KeepaliveTime = 3
	}
	if c.CNI.BGP.BirdConfigPath == "" {
		c.CNI.BGP.BirdConfigPath = "/etc/bird.conf"
	}
	if c.CNI.BGP.BirdReloadCmd == "" {
		c.CNI.BGP.BirdReloadCmd = "birdc configure"
	}
	if c.CNI.WireGuard.Interface == "" {
		c.CNI.WireGuard.Interface = "wg-basalt0"
	}
	if c.CNI.WireGuard.MTU <= 0 {
		c.CNI.WireGuard.MTU = 1420
	}
	if c.ServicePlane.IPVS.DummyInterface == "" {
		c.ServicePlane.IPVS.DummyInterface = "kube-ipvs0"
	}
	if c.ServicePlane.IPVS.Scheduler == "" {
		c.ServicePlane.IPVS.Scheduler = "rr"
	}
	if c.ServicePlane.DNSForward.ClusterDomain == "" {
		c.ServicePlane.DNSForward.ClusterDomain = "cluster.local"
	}
	if c.ServicePlane.DNSForward.ListenAddr == "" {
		c.ServicePlane.DNSForward.ListenAddr = "127.0.0.54:53"
	}
	if c.Health.ListenAddr == "" {
		c.Health.ListenAddr = "127.0.0.1:19090"
	}
	if c.Scope.RouteProtocol == 0 {
		c.Scope.RouteProtocol = 188
	}
}

func (c *Config) Validate() error {
	if strings.TrimSpace(c.VirtualNode.Name) == "" {
		return errors.New("virtualNode.name is required")
	}
	pub, err := netip.ParseAddr(strings.TrimSpace(c.VirtualNode.PublicIP))
	if err != nil || !pub.Is4() {
		return fmt.Errorf("virtualNode.publicIP must be a valid IPv4 address: %q", c.VirtualNode.PublicIP)
	}
	if !slices.Contains(validDrivers, c.CNI.Driver) {
		return fmt.Errorf("unsupported cni.driver %q (allowed: %s)", c.CNI.Driver, strings.Join(validDrivers, ", "))
	}
	if c.CNI.Driver != "bgp-bird" {
		retPrefix, err := netip.ParsePrefix(strings.TrimSpace(c.VirtualNode.ReturnCIDR))
		if err != nil || !retPrefix.Addr().Is4() || retPrefix.Bits() == 0 {
			return fmt.Errorf("virtualNode.returnCIDR must be a valid non-default IPv4 CIDR: %q", c.VirtualNode.ReturnCIDR)
		}
		retIP, err := netip.ParseAddr(strings.TrimSpace(c.VirtualNode.ReturnIP))
		if err != nil || !retIP.Is4() || !retPrefix.Contains(retIP) {
			return fmt.Errorf("virtualNode.returnIP %q must be an IPv4 address within returnCIDR %q", c.VirtualNode.ReturnIP, c.VirtualNode.ReturnCIDR)
		}
	}
	if len(c.Scope.AllowedPodCIDRs) == 0 && len(c.Scope.AllowedServiceCIDRs) == 0 {
		return errors.New("scope must define at least one allowedPodCIDRs or allowedServiceCIDRs entry")
	}
	for _, raw := range append(slices.Clone(c.Scope.AllowedPodCIDRs), c.Scope.AllowedServiceCIDRs...) {
		p, err := netip.ParsePrefix(strings.TrimSpace(raw))
		if err != nil {
			return fmt.Errorf("invalid scope CIDR %q: %w", raw, err)
		}
		if p.Bits() == 0 {
			return fmt.Errorf("scope CIDR %q cannot be a default route", raw)
		}
	}
	if c.Scope.RouteProtocol < 16 || c.Scope.RouteProtocol > 253 {
		return fmt.Errorf("scope.routeProtocol must be between 16 and 253, got %d", c.Scope.RouteProtocol)
	}
	if strings.TrimSpace(c.Scope.ServiceSelector) != "" {
		if _, err := labels.Parse(c.Scope.ServiceSelector); err != nil {
			return fmt.Errorf("invalid scope.serviceSelector %q: %w", c.Scope.ServiceSelector, err)
		}
	}
	if c.ServicePlane.ProxySync.Enabled {
		if c.ServicePlane.ProxySync.Backend != "haproxy" && c.ServicePlane.ProxySync.Backend != "nginx" {
			return fmt.Errorf("unsupported servicePlane.proxySync.backend %q", c.ServicePlane.ProxySync.Backend)
		}
		if strings.TrimSpace(c.ServicePlane.ProxySync.OutputPath) == "" {
			return errors.New("servicePlane.proxySync.outputPath is required when proxySync is enabled")
		}
	}
	if c.ServicePlane.DNSForward.Enabled {
		ip, err := netip.ParseAddr(strings.TrimSpace(c.ServicePlane.DNSForward.CoreDNSClusterIP))
		if err != nil || !ip.Is4() {
			return fmt.Errorf("invalid servicePlane.dnsForward.coreDNSClusterIP %q", c.ServicePlane.DNSForward.CoreDNSClusterIP)
		}
	}
	return nil
}
