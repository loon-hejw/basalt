package vnode

import (
	"context"
	"fmt"
	"maps"
	"slices"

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

func (r *Registrar) Ensure(ctx context.Context, driverAnnotations map[string]string) error {
	if !r.cfg.RegisterNode {
		return nil
	}
	nodes := r.client.CoreV1().Nodes()
	existing, err := nodes.Get(ctx, r.cfg.Name, metav1.GetOptions{})
	var saved *corev1.Node
	if apierrors.IsNotFound(err) {
		n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: r.cfg.Name}}
		r.applySpec(n, driverAnnotations)
		if saved, err = nodes.Create(ctx, n, metav1.CreateOptions{}); err != nil {
			return fmt.Errorf("create virtual node %q: %w", r.cfg.Name, err)
		}
	} else if err != nil {
		return fmt.Errorf("get virtual node %q: %w", r.cfg.Name, err)
	} else {
		n := existing.DeepCopy()
		r.applySpec(n, driverAnnotations)
		if saved, err = nodes.Update(ctx, n, metav1.UpdateOptions{}); err != nil {
			return fmt.Errorf("update virtual node %q: %w", r.cfg.Name, err)
		}
	}
	cp := saved.DeepCopy()
	cp.Status.Addresses = []corev1.NodeAddress{
		{Type: corev1.NodeInternalIP, Address: r.cfg.PublicIP},
		{Type: corev1.NodeHostName, Address: r.cfg.Name},
	}
	if _, err := nodes.UpdateStatus(ctx, cp, metav1.UpdateOptions{}); err != nil {
		return fmt.Errorf("update virtual node status %q: %w", r.cfg.Name, err)
	}
	return nil
}

func (r *Registrar) applySpec(n *corev1.Node, ann map[string]string) {
	if n.Labels == nil {
		n.Labels = map[string]string{}
	}
	n.Labels[RoleLabelKey], n.Labels[ExcludeLBLabelKey] = RoleLabelVal, "true"
	if n.Annotations == nil {
		n.Annotations = map[string]string{}
	}
	maps.Copy(n.Annotations, ann)
	n.Spec.Unschedulable = true
	if r.cfg.ReturnCIDR != "" {
		n.Spec.PodCIDR, n.Spec.PodCIDRs = r.cfg.ReturnCIDR, []string{r.cfg.ReturnCIDR}
	}
	if !slices.ContainsFunc(n.Spec.Taints, func(t corev1.Taint) bool {
		return t.Key == TaintKey && t.Effect == corev1.TaintEffectNoSchedule
	}) {
		n.Spec.Taints = append(n.Spec.Taints, corev1.Taint{Key: TaintKey, Value: "true", Effect: corev1.TaintEffectNoSchedule})
	}
}

func (r *Registrar) Cleanup(ctx context.Context) error {
	if !r.cfg.RegisterNode {
		return nil
	}
	if err := r.client.CoreV1().Nodes().Delete(ctx, r.cfg.Name, metav1.DeleteOptions{}); !apierrors.IsNotFound(err) {
		return err
	}
	return nil
}
