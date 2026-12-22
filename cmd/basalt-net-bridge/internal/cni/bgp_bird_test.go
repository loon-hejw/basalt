package cni

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hejw/basalt/cmd/basalt-net-bridge/internal/config"
	"github.com/hejw/basalt/cmd/basalt-net-bridge/internal/guard"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestBGPBirdDriverRendersStrictPrefixFilter(t *testing.T) {
	confPath := filepath.Join(t.TempDir(), "bird.conf")
	g, err := guard.New(config.ScopeConfig{
		AllowedPodCIDRs:     []string{"10.42.0.0/16"},
		AllowedServiceCIDRs: []string{"10.44.0.0/24"},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	d := NewBGPBirdDriver(
		config.VirtualNodeConfig{Name: "lb-1", PublicIP: "10.240.0.11"},
		config.BGPConfig{LocalASN: 65000, ClusterASN: 65001, HoldTime: 9, KeepaliveTime: 3, BirdConfigPath: confPath},
	)
	reloads := 0
	d.reloadFn = func(string) error { reloads++; return nil }
	if _, err := d.Init(context.Background(), g); err != nil {
		t.Fatal(err)
	}
	w1 := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "worker-1"},
		Status:     corev1.NodeStatus{Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "10.240.0.2"}}},
	}
	if ok, err := d.ReconcilePeer(context.Background(), w1); err != nil || !ok {
		t.Fatalf("ReconcilePeer failed: ok=%v err=%v", ok, err)
	}
	raw, err := os.ReadFile(confPath)
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	for _, want := range []string{"merge paths on;", "10.42.0.0/16+", "10.44.0.0/24+", "neighbor 10.240.0.2 as 65001;", "reject;"} {
		if !strings.Contains(text, want) {
			t.Errorf("bird.conf missing %q:\n%s", want, text)
		}
	}
	if reloads != 1 {
		t.Fatalf("expected 1 reload, got %d", reloads)
	}
}
