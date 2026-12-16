// Command basalt-k8s-controller reconciles the upstream agent-sandbox APIs
// in a tenant namespace, using only basalt RuntimeClasses for its Pods.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"

	core "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/agent-sandbox/controllers"
	extension "sigs.k8s.io/agent-sandbox/extensions/api/v1alpha1"
	pools "sigs.k8s.io/agent-sandbox/extensions/controllers"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metrics "sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

// SandboxTemplate is the upstream immutable input to the Claim and WarmPool
// reconcilers. Both reconcilers and the standalone Sandbox use this Pod client.
type podClient struct {
	client.Client
	defaultClass string
}

func (c podClient) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if pod, ok := obj.(*core.Pod); ok {
		if err := preparePod(pod, c.defaultClass); err != nil {
			return err
		}
	}
	return c.Client.Create(ctx, obj, opts...)
}
func (c podClient) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	if pod, ok := obj.(*core.Pod); ok {
		if err := preparePod(pod, c.defaultClass); err != nil {
			return err
		}
	}
	return c.Client.Update(ctx, obj, opts...)
}
func (c podClient) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	if pod, ok := obj.(*core.Pod); ok {
		if err := preparePod(pod, c.defaultClass); err != nil {
			return err
		}
	}
	return c.Client.Patch(ctx, obj, patch, opts...)
}
func validClass(s string) bool { return s == "basalt-container" || s == "basalt-microvm" }
func preparePod(p *core.Pod, defaultClass string) error {
	if p.Spec.RuntimeClassName == nil {
		p.Spec.RuntimeClassName = &defaultClass
	}
	class := *p.Spec.RuntimeClassName
	if !validClass(class) {
		return fmt.Errorf("unsupported sandbox RuntimeClass %q", class)
	}
	if p.Spec.HostIPC || p.Spec.HostPID || p.Spec.HostNetwork {
		return errors.New("sandbox Pods require isolated namespaces")
	}
	if p.Spec.AutomountServiceAccountToken == nil {
		b := false
		p.Spec.AutomountServiceAccountToken = &b
	}
	warm := false
	for _, o := range p.OwnerReferences {
		if o.Controller != nil && *o.Controller && o.Kind == "SandboxWarmPool" {
			warm = true
		}
	}
	sa := p.Spec.ServiceAccountName
	if sa == "" {
		sa = p.Spec.DeprecatedServiceAccount
	}
	if warm && (*p.Spec.AutomountServiceAccountToken || (sa != "" && sa != "default")) {
		return errors.New("warm pool cannot carry workload credentials")
	}
	for _, key := range []string{"basalt.io/policy", "basalt.io/cache-mounts", "basalt.io/preview-ports", "basalt.io/credentials"} {
		val, ok := p.Annotations[key]
		if !ok {
			continue
		}
		if warm && key == "basalt.io/credentials" {
			return errors.New("warm pool cannot carry credential annotations")
		}
		if strings.TrimSpace(val) == "" || !json.Valid([]byte(val)) {
			return fmt.Errorf("invalid JSON in annotation %q", key)
		}
	}
	for _, v := range p.Spec.Volumes {
		if v.HostPath != nil {
			return fmt.Errorf("hostPath %q is unsupported", v.Name)
		}
		if warm && v.EmptyDir == nil {
			return fmt.Errorf("warm pool requires neutral emptyDir storage: %s", v.Name)
		}
		if class == "basalt-microvm" && v.EmptyDir == nil && v.Projected == nil && v.PersistentVolumeClaim == nil {
			return fmt.Errorf("unsupported microVM volume %q", v.Name)
		}
	}
	containers := append(append([]core.Container(nil), p.Spec.InitContainers...), p.Spec.Containers...)
	for _, ctr := range containers {
		sc := ctr.SecurityContext
		if sc != nil && sc.Privileged != nil && *sc.Privileged {
			return fmt.Errorf("privileged sandbox container %q", ctr.Name)
		}
		for _, port := range ctr.Ports {
			if port.HostPort != 0 {
				return fmt.Errorf("hostPort %d is unsupported on sandbox container %q", port.HostPort, ctr.Name)
			}
		}
		if warm {
			if len(ctr.EnvFrom) > 0 {
				return errors.New("warm pool cannot import tenant environment")
			}
			for _, v := range ctr.Env {
				if v.ValueFrom != nil && (v.ValueFrom.SecretKeyRef != nil || v.ValueFrom.ConfigMapKeyRef != nil) {
					return errors.New("warm pool cannot import tenant configuration")
				}
			}
		}
		if class == "basalt-microvm" {
			for _, m := range ctr.VolumeMounts {
				for _, v := range p.Spec.Volumes {
					if v.Name == m.Name && v.PersistentVolumeClaim != nil {
						return fmt.Errorf("microVM PVC %q requires volumeDevices and volumeMode Block", v.Name)
					}
				}
			}
		}
	}
	for _, ec := range p.Spec.EphemeralContainers {
		sc := ec.SecurityContext
		if sc != nil && sc.Privileged != nil && *sc.Privileged {
			return fmt.Errorf("privileged sandbox ephemeral container %q", ec.Name)
		}
		if warm {
			if len(ec.EnvFrom) > 0 {
				return errors.New("warm pool cannot import tenant environment")
			}
			for _, v := range ec.Env {
				if v.ValueFrom != nil && (v.ValueFrom.SecretKeyRef != nil || v.ValueFrom.ConfigMapKeyRef != nil) {
					return errors.New("warm pool cannot import tenant configuration")
				}
			}
		}
	}
	return nil
}

// The upstream reconcilers require an instrumenter even with tracing disabled.
type instrumenter struct{}

func (instrumenter) StartSpan(ctx context.Context, _ meta.Object, _ string, _ map[string]string) (context.Context, func()) {
	return ctx, func() {}
}
func (instrumenter) GetTraceContext(context.Context) string              { return "" }
func (instrumenter) AddEvent(context.Context, string, map[string]string) {}
func (instrumenter) IsRecording(context.Context) bool                    { return false }

func run() error {
	ns := flag.String("namespace", os.Getenv("POD_NAMESPACE"), "namespace containing managed sandboxes")
	runtime := flag.String("runtime-class", "basalt-container", "default sandbox RuntimeClass")
	probe := flag.String("health-address", ":8081", "probe listener")
	election := flag.Bool("leader-elect", true, "coordinate controller replicas")
	flag.Parse()
	if len(validation.IsDNS1123Label(*ns)) != 0 || !validClass(*runtime) {
		return errors.New("a tenant namespace and supported default RuntimeClass are required")
	}
	ctrl.SetLogger(zap.New())
	scheme := controllers.Scheme
	if err := extension.AddToScheme(scheme); err != nil {
		return err
	}
	cfg, err := ctrl.GetConfig()
	if err != nil {
		return err
	}
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{Scheme: scheme, Cache: cache.Options{DefaultNamespaces: map[string]cache.Config{*ns: {}}}, Metrics: metrics.Options{BindAddress: "0"}, HealthProbeBindAddress: *probe, LeaderElection: *election, LeaderElectionNamespace: *ns, LeaderElectionID: "basalt-agent-sandbox"})
	if err != nil {
		return err
	}
	cl := podClient{mgr.GetClient(), *runtime}
	if err = (&controllers.SandboxReconciler{Client: cl, Scheme: scheme, Tracer: instrumenter{}}).SetupWithManager(mgr); err != nil {
		return err
	}
	if err = (&pools.SandboxClaimReconciler{Client: cl, Scheme: scheme, Recorder: mgr.GetEventRecorderFor("basalt-claims"), Tracer: instrumenter{}}).SetupWithManager(mgr); err != nil {
		return err
	}
	if err = (&pools.SandboxWarmPoolReconciler{Client: cl}).SetupWithManager(mgr); err != nil {
		return err
	}
	if err = mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		return err
	}
	if err = mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		return err
	}
	return mgr.Start(ctrl.SetupSignalHandler())
}
func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
