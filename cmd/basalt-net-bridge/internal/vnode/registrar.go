package vnode

import (
	"context"
	"fmt"
	"maps"

	"github.com/hejw/basalt/cmd/basalt-net-bridge/internal/config"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

const (
	RoleLabelKey      = "node.basalt.io/role"
	RoleLabelVal      = "network-bridge"
	TaintKey          = "node.basalt.io/network-only"
	ExcludeLBLabelKey = "node.kubernetes.io/exclude-from-external-load-balancers"
)

type Registrar struct {
	client kubernetes.Interface
	cfg    config.VirtualNodeConfig
}

func NewRegistrar(client kubernetes.Interface, cfg config.VirtualNodeConfig) *Registrar {
	return &Registrar{client: client, cfg: cfg}
}

// Ensure creates or updates an unschedulable, network-only virtual Node object
// carrying CNI annotations so real cluster nodes automatically install return
// tunnel routes back to this external LB without running kubelet.
func (r *Registrar) Ensure(ctx context.Context, driverAnnotations map[string]string) error {
	if !r.cfg.RegisterNode {
		return nil
	}
	nodes := r.client.CoreV1().Nodes()
	existing, err := nodes.Get(ctx, r.cfg.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		node := r.buildNode(driverAnnotations)
		created, cerr := nodes.Create(ctx, node, metav1.CreateOptions{})
		if cerr != nil {
			return fmt.Errorf("create virtual node %q: %w", r.cfg.Name, cerr)
		}
		return r.syncStatus(ctx, created)
	}
	if err != nil {
		return fmt.Errorf("get virtual node %q: %w", r.cfg.Name, err)
	}
	updated := existing.DeepCopy()
	if updated.Labels == nil {
		updated.Labels = map[string]string{}
	}
	updated.Labels[RoleLabelKey] = RoleLabelVal
	updated.Labels[ExcludeLBLabelKey] = "true"
	if updated.Annotations == nil {
		updated.Annotations = map[string]string{}
	}
	maps.Copy(updated.Annotations, driverAnnotations)
	updated.Spec.Unschedulable = true
	if r.cfg.ReturnCIDR != "" {
		updated.Spec.PodCIDR = r.cfg.ReturnCIDR
		updated.Spec.PodCIDRs = []string{r.cfg.ReturnCIDR}
	}
	updated.Spec.Taints = ensureTaint(updated.Spec.Taints)
	saved, err := nodes.Update(ctx, updated, metav1.UpdateOptions{})
	if err != nil {
		return fmt.Errorf("update virtual node %q: %w", r.cfg.Name, err)
	}
	return r.syncStatus(ctx, saved)
}

func (r *Registrar) Cleanup(ctx context.Context) error {
	if !r.cfg.RegisterNode {
		return nil
	}
	err := r.client.CoreV1().Nodes().Delete(ctx, r.cfg.Name, metav1.DeleteOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

func (r *Registrar) buildNode(driverAnnotations map[string]string) *corev1.Node {
	ann := map[string]string{}
	maps.Copy(ann, driverAnnotations)
	var cidrs []string
	if r.cfg.ReturnCIDR != "" {
		cidrs = []string{r.cfg.ReturnCIDR}
	}
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: r.cfg.Name,
			Labels: map[string]string{
				RoleLabelKey:      RoleLabelVal,
				ExcludeLBLabelKey: "true",
			},
			Annotations: ann,
		},
		Spec: corev1.NodeSpec{
			Unschedulable: true,
			PodCIDR:       r.cfg.ReturnCIDR,
			PodCIDRs:      cidrs,
			Taints:        ensureTaint(nil),
		},
	}
}

func (r *Registrar) syncStatus(ctx context.Context, node *corev1.Node) error {
	cp := node.DeepCopy()
	cp.Status.Addresses = []corev1.NodeAddress{
		{Type: corev1.NodeInternalIP, Address: r.cfg.PublicIP},
		{Type: corev1.NodeHostName, Address: r.cfg.Name},
	}
	// Intentionally do NOT set NodeReady=True so system DaemonSets without
	// explicit virtual-node affinity do not schedule pods onto this node.
	if _, err := r.client.CoreV1().Nodes().UpdateStatus(ctx, cp, metav1.UpdateOptions{}); err != nil {
		return fmt.Errorf("update virtual node status %q: %w", r.cfg.Name, err)
	}
	return nil
}

func ensureTaint(in []corev1.Taint) []corev1.Taint {
	for _, t := range in {
		if t.Key == TaintKey && t.Effect == corev1.TaintEffectNoSchedule {
			return in
		}
	}
	return append(in, corev1.Taint{
		Key:    TaintKey,
		Value:  "true",
		Effect: corev1.TaintEffectNoSchedule,
	})
}
