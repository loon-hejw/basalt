package slb

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/hejw/basalt/cmd/basalt-net-bridge/internal/config"
	"github.com/hejw/basalt/cmd/basalt-net-bridge/internal/guard"
)

// HealthStatus mirrors the JSON payload returned by /healthz.
type HealthStatus struct {
	Ready       bool   `json:"ready"`
	Driver      string `json:"driver"`
	TunnelReady bool   `json:"tunnel_ready"`
	Synced      bool   `json:"synced"`
	Healthy     bool   `json:"healthy"`
	Peers       int64  `json:"peers"`
	Services    int64  `json:"services"`
	LastError   string `json:"last_error,omitempty"`
}

// FetchStatus queries a live basalt-slb daemon's /healthz endpoint.
func FetchStatus(ctx context.Context, baseAddr string, client *http.Client) (HealthStatus, error) {
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Second}
	}
	baseAddr = strings.TrimRight(baseAddr, "/")
	if !strings.HasPrefix(baseAddr, "http://") && !strings.HasPrefix(baseAddr, "https://") {
		baseAddr = "http://" + baseAddr
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseAddr+"/healthz", nil)
	if err != nil {
		return HealthStatus{}, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return HealthStatus{}, fmt.Errorf("connect to %s: %w", baseAddr, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return HealthStatus{}, err
	}
	var st HealthStatus
	if err := json.Unmarshal(body, &st); err != nil {
		return HealthStatus{}, fmt.Errorf("parse healthz (%d): %w", resp.StatusCode, err)
	}
	return st, nil
}

// WriteStatus renders a human-readable or JSON status summary.
func WriteStatus(w io.Writer, st HealthStatus, asJSON bool) error {
	if asJSON {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(st)
	}
	state := "NOT READY"
	if st.Ready {
		state = "READY"
	}
	fmt.Fprintf(w, "Basalt SLB Status: %s\n", state)
	fmt.Fprintf(w, "  CNI Driver   : %s\n", st.Driver)
	fmt.Fprintf(w, "  Tunnel Ready : %v\n", st.TunnelReady)
	fmt.Fprintf(w, "  K8s Synced   : %v\n", st.Synced)
	fmt.Fprintf(w, "  Active Peers : %d\n", st.Peers)
	fmt.Fprintf(w, "  Services     : %d\n", st.Services)
	if st.LastError != "" {
		fmt.Fprintf(w, "  Last Error   : %s\n", st.LastError)
	}
	return nil
}

// RunDoctor checks SLB configuration, route safety guard, and host tooling.
func RunDoctor(w io.Writer, cfgPath string) error {
	fmt.Fprintln(w, "Basalt SLB Doctor")
	check := func(name string, ok bool, detail string) {
		tag := "OK  "
		if !ok {
			tag = "WARN"
		}
		fmt.Fprintf(w, "  [%s] %-16s %s\n", tag, name, detail)
	}
	for _, bin := range []string{"keepalived", "haproxy", "ipvsadm", "birdc"} {
		p, err := exec.LookPath(bin)
		if err == nil {
			check(bin, true, p)
		} else {
			check(bin, false, "not found in PATH (optional depending on mode)")
		}
	}
	if cfgPath == "" {
		return nil
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		check("config", false, err.Error())
		return err
	}
	check("config", true, fmt.Sprintf("vnode=%s driver=%s rtprot=%d", cfg.VirtualNode.Name, cfg.CNI.Driver, cfg.Scope.RouteProtocol))
	_, kcErr := os.Stat(cfg.Cluster.Kubeconfig)
	check("kubeconfig", kcErr == nil, cfg.Cluster.Kubeconfig)
	hostSubnets, _ := guard.DiscoverHostSubnets(cfg.CNI.VXLAN.Interface, cfg.ServicePlane.IPVS.DummyInterface, cfg.CNI.WireGuard.Interface)
	if _, err := guard.New(cfg.Scope, hostSubnets); err != nil {
		check("safety-guard", false, err.Error())
		return err
	}
	check("safety-guard", true, fmt.Sprintf("validated %d host subnets against Pod/Service CIDRs", len(hostSubnets)))
	return nil
}
