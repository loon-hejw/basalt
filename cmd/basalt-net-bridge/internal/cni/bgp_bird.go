package cni

import (
	"context"
	"fmt"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/hejw/basalt/cmd/basalt-net-bridge/internal/config"
	"github.com/hejw/basalt/cmd/basalt-net-bridge/internal/guard"
	corev1 "k8s.io/api/core/v1"
)

// BGPBirdDriver dynamically renders a hardened BIRD2 configuration (zero
// CAP_SYS_ADMIN, strict prefix allowlist, ECMP merge paths on) from discovered
// Kubernetes worker nodes and hot-reloads BIRD2 via `birdc configure`.
type BGPBirdDriver struct {
	vnodeCfg config.VirtualNodeConfig
	bgpCfg   config.BGPConfig
	guard    *guard.SafetyGuard
	reloadFn func(cmd string) error

	mu          sync.Mutex
	peers       map[string]netip.Addr
	lastContent string
}

func NewBGPBirdDriver(vnodeCfg config.VirtualNodeConfig, bgpCfg config.BGPConfig) *BGPBirdDriver {
	return &BGPBirdDriver{
		vnodeCfg: vnodeCfg,
		bgpCfg:   bgpCfg,
		peers:    map[string]netip.Addr{},
		reloadFn: defaultBirdReload,
	}
}

func defaultBirdReload(cmdline string) error {
	fields := strings.Fields(cmdline)
	if len(fields) == 0 {
		return nil
	}
	out, err := exec.Command(fields[0], fields[1:]...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("reload bird (%s): %w: %s", cmdline, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (d *BGPBirdDriver) Name() string { return "bgp-bird" }

func (d *BGPBirdDriver) Init(_ context.Context, g *guard.SafetyGuard) (LocalEndpoint, error) {
	d.guard = g
	return LocalEndpoint{}, nil
}

func (d *BGPBirdDriver) ReconcilePeer(_ context.Context, node *corev1.Node) (bool, error) {
	if node.Name == d.vnodeCfg.Name {
		return false, nil
	}
	if _, isCP := node.Labels["node-role.kubernetes.io/control-plane"]; isCP {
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
	return true, d.syncConfigLocked()
}

func (d *BGPBirdDriver) RemovePeer(_ context.Context, nodeName string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, ok := d.peers[nodeName]; !ok {
		return nil
	}
	delete(d.peers, nodeName)
	return d.syncConfigLocked()
}

func (d *BGPBirdDriver) Healthy() error { return nil }
func (d *BGPBirdDriver) Cleanup() error { return nil }

func (d *BGPBirdDriver) RenderConfig() string {
	var allowed []string
	for _, p := range d.guard.AllowedServiceCIDRs() {
		allowed = append(allowed, p.String()+"+")
	}
	for _, p := range d.guard.AllowedPodCIDRs() {
		allowed = append(allowed, p.String()+"+")
	}
	slices.Sort(allowed)
	allowedSet := strings.Join(allowed, ", ")

	var names []string
	for name := range d.peers {
		names = append(names, name)
	}
	slices.Sort(names)

	var b strings.Builder
	fmt.Fprintf(&b, "# Managed by basalt-net-bridge (bgp-bird)\n")
	fmt.Fprintf(&b, "router id %s;\n\n", d.vnodeCfg.PublicIP)
	fmt.Fprintf(&b, "protocol device {\n    scan time 10;\n}\n\n")
	fmt.Fprintf(&b, "protocol kernel {\n    ipv4 {\n        import none;\n        export where net ~ [ %s ];\n    };\n    merge paths on;\n}\n\n", allowedSet)
	fmt.Fprintf(&b, "filter cluster_in {\n    if net ~ [ %s ] then accept;\n    reject;\n}\n\n", allowedSet)
	fmt.Fprintf(&b, "template bgp cluster_worker {\n")
	fmt.Fprintf(&b, "    local %s as %d;\n", d.vnodeCfg.PublicIP, d.bgpCfg.LocalASN)
	fmt.Fprintf(&b, "    hold time %d;\n", d.bgpCfg.HoldTime)
	fmt.Fprintf(&b, "    keepalive time %d;\n", d.bgpCfg.KeepaliveTime)
	if d.bgpCfg.Password != "" {
		fmt.Fprintf(&b, "    password %q;\n", d.bgpCfg.Password)
	}
	fmt.Fprintf(&b, "    ipv4 {\n        import filter cluster_in;\n        export none;\n    };\n}\n\n")
	for _, name := range names {
		safeName := strings.NewReplacer("-", "_", ".", "_").Replace(name)
		fmt.Fprintf(&b, "protocol bgp peer_%s from cluster_worker {\n    neighbor %s as %d;\n}\n", safeName, d.peers[name], d.bgpCfg.ClusterASN)
	}
	return b.String()
}

func (d *BGPBirdDriver) syncConfigLocked() error {
	content := d.RenderConfig()
	if content == d.lastContent {
		return nil
	}
	dir := filepath.Dir(d.bgpCfg.BirdConfigPath)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	tmp := d.bgpCfg.BirdConfigPath + ".tmp"
	if err := os.WriteFile(tmp, []byte(content), 0644); err != nil {
		return err
	}
	if err := os.Rename(tmp, d.bgpCfg.BirdConfigPath); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	d.lastContent = content
	if d.reloadFn != nil {
		return d.reloadFn(d.bgpCfg.BirdReloadCmd)
	}
	return nil
}
