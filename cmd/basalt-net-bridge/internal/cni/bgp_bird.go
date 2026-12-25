package cni

import (
	"bytes"
	"context"
	"maps"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"text/template"

	"github.com/hejw/basalt/cmd/basalt-net-bridge/internal/config"
	"github.com/hejw/basalt/cmd/basalt-net-bridge/internal/guard"
	corev1 "k8s.io/api/core/v1"
)

var birdConfTmpl = template.Must(template.New("bird").Parse(`# Managed by basalt-net-bridge (bgp-bird)
router id {{.PublicIP}};

protocol device {
    scan time 10;
}

protocol kernel {
    ipv4 {
        import none;
        export where net ~ [ {{.AllowedSet}} ];
    };
    merge paths on;
}

filter cluster_in {
    if net ~ [ {{.AllowedSet}} ] then accept;
    reject;
}

template bgp cluster_worker {
    local {{.PublicIP}} as {{.LocalASN}};
    hold time {{.HoldTime}};
    keepalive time {{.KeepaliveTime}};
{{- if .Password}}
    password {{printf "%q" .Password}};
{{- end}}
    ipv4 {
        import filter cluster_in;
        export none;
    };
}

{{range .Peers}}protocol bgp peer_{{.SafeName}} from cluster_worker {
    neighbor {{.IP}} as {{$.ClusterASN}};
}
{{end}}`))

type BGPBirdDriver struct {
	vnodeCfg    config.VirtualNodeConfig
	bgpCfg      config.BGPConfig
	guard       *guard.SafetyGuard
	reloadFn    func(cmd string) error
	mu          sync.Mutex
	peers       map[string]netip.Addr
	lastContent string
}

func NewBGPBirdDriver(vnodeCfg config.VirtualNodeConfig, bgpCfg config.BGPConfig) *BGPBirdDriver {
	return &BGPBirdDriver{
		vnodeCfg: vnodeCfg, bgpCfg: bgpCfg, peers: map[string]netip.Addr{},
		reloadFn: func(cmdline string) error { return config.ExecReload("bird", cmdline) },
	}
}

func (d *BGPBirdDriver) Name() string   { return "bgp-bird" }
func (d *BGPBirdDriver) Healthy() error { return nil }
func (d *BGPBirdDriver) Cleanup() error { return nil }
func (d *BGPBirdDriver) Init(_ context.Context, g *guard.SafetyGuard) (LocalEndpoint, error) {
	d.guard = g
	return LocalEndpoint{}, nil
}

func (d *BGPBirdDriver) ReconcilePeer(_ context.Context, node *corev1.Node) (bool, error) {
	if _, isCP := node.Labels["node-role.kubernetes.io/control-plane"]; isCP || node.Name == d.vnodeCfg.Name {
		return false, nil
	}
	ip, ok := nodeInternalIP(node)
	if !ok {
		return false, nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.peers[node.Name] == ip {
		return true, nil
	}
	d.peers[node.Name] = ip
	return true, config.WriteAndReload(d.bgpCfg.BirdConfigPath, d.RenderConfig(), d.bgpCfg.BirdReloadCmd, &d.lastContent, d.reloadFn)
}

func (d *BGPBirdDriver) RemovePeer(_ context.Context, nodeName string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, ok := d.peers[nodeName]; !ok {
		return nil
	}
	delete(d.peers, nodeName)
	return config.WriteAndReload(d.bgpCfg.BirdConfigPath, d.RenderConfig(), d.bgpCfg.BirdReloadCmd, &d.lastContent, d.reloadFn)
}

func (d *BGPBirdDriver) RenderConfig() string {
	var allowed []string
	for _, p := range slices.Concat(d.guard.AllowedServiceCIDRs(), d.guard.AllowedPodCIDRs()) {
		allowed = append(allowed, p.String()+"+")
	}
	slices.Sort(allowed)
	repl := strings.NewReplacer("-", "_", ".", "_")
	type birdPeer struct {
		SafeName string
		IP       netip.Addr
	}
	var peers []birdPeer
	for _, name := range slices.Sorted(maps.Keys(d.peers)) {
		peers = append(peers, birdPeer{SafeName: repl.Replace(name), IP: d.peers[name]})
	}
	var buf bytes.Buffer
	_ = birdConfTmpl.Execute(&buf, struct {
		config.BGPConfig
		PublicIP, AllowedSet string
		Peers                []birdPeer
	}{d.bgpCfg, d.vnodeCfg.PublicIP, strings.Join(allowed, ", "), peers})
	return buf.String()
}
