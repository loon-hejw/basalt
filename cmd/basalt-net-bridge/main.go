// Command basalt-net-bridge runs a kubelet-free virtual Kubernetes network node
// on external Linux LB hosts, bridging Flannel/Canal, Calico, Cilium/BGP,
// Kube-OVN, or WireGuard cluster data planes with local IPVS / ProxySync.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/hejw/basalt/cmd/basalt-net-bridge/internal/cni"
	"github.com/hejw/basalt/cmd/basalt-net-bridge/internal/config"
	"github.com/hejw/basalt/cmd/basalt-net-bridge/internal/guard"
	"github.com/hejw/basalt/cmd/basalt-net-bridge/internal/health"
	"github.com/hejw/basalt/cmd/basalt-net-bridge/internal/serviceplane"
	"github.com/hejw/basalt/cmd/basalt-net-bridge/internal/vnode"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/clientcmd"
)

const version = "0.1.0"

func buildDriver(name string, cfg *config.Config) (cni.Driver, error) {
	switch name {
	case "flannel-vxlan", "flannel-hostgw":
		return cni.NewFlannelDriver(name, cfg.VirtualNode, cfg.CNI.VXLAN), nil
	case "calico-vxlan", "calico-ipip":
		return cni.NewCalicoDriver(name, cfg.VirtualNode, cfg.CNI.VXLAN, cfg.CNI.IPIP), nil
	case "bgp-bird":
		return cni.NewBGPBirdDriver(cfg.VirtualNode, cfg.CNI.BGP), nil
	case "wireguard":
		return cni.NewWireGuardDriver(cfg.VirtualNode, cfg.CNI.WireGuard), nil
	case "cilium-external":
		return cni.NewCiliumExternalAdapter(), nil
	case "kubeovn-gateway":
		return cni.NewKubeOVNGatewayAdapter(), nil
	default:
		return nil, fmt.Errorf("unsupported CNI driver %q", name)
	}
}

func run() error {
	cfgPath := flag.String("config", "/etc/basalt-net-bridge/config.yaml", "path to basalt-net-bridge YAML config")
	dryRun := flag.Bool("dry-run", false, "validate config and exit")
	showVersion := flag.Bool("version", false, "print version and exit")
	flag.Parse()

	if *showVersion {
		fmt.Println("basalt-net-bridge", version)
		return nil
	}
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	if *dryRun {
		fmt.Printf("config valid: vnode=%s driver=%s\n", cfg.VirtualNode.Name, cfg.CNI.Driver)
		return nil
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	restCfg, err := clientcmd.BuildConfigFromFlags("", cfg.Cluster.Kubeconfig)
	if err != nil {
		return fmt.Errorf("load kubeconfig: %w", err)
	}
	client, err := kubernetes.NewForConfig(restCfg)
	if err != nil {
		return fmt.Errorf("create k8s client: %w", err)
	}

	driverName := cfg.CNI.Driver
	if driverName == "auto" {
		nodeList, err := client.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
		if err != nil {
			return fmt.Errorf("list nodes for CNI auto-detection: %w", err)
		}
		driverName = cni.DetectDriver(nodeList.Items)
		log.Printf("auto-detected CNI driver: %s", driverName)
	}

	hostSubnets, err := guard.DiscoverHostSubnets(cfg.CNI.VXLAN.Interface, cfg.ServicePlane.IPVS.DummyInterface, cfg.CNI.WireGuard.Interface)
	if err != nil {
		log.Printf("warning: host subnet discovery failed: %v", err)
	}
	safetyGuard, err := guard.New(cfg.Scope, hostSubnets)
	if err != nil {
		return err
	}
	// Reap any stale routes left by a previous crash before initializing.
	if err := guard.CleanupOwnedRoutes(safetyGuard.RouteProtocol()); err != nil {
		log.Printf("warning: stale route cleanup: %v", err)
	}

	drv, err := buildDriver(driverName, cfg)
	if err != nil {
		return err
	}
	hState := health.NewState(drv.Name())

	localEP, err := drv.Init(ctx, safetyGuard)
	if err != nil {
		return fmt.Errorf("init driver %s: %w", drv.Name(), err)
	}
	defer func() {
		log.Printf("cleaning up CNI driver %s...", drv.Name())
		if cerr := drv.Cleanup(); cerr != nil {
			log.Printf("driver cleanup error: %v", cerr)
		}
	}()
	hState.SetTunnelReady(true)

	reg := vnode.NewRegistrar(client, cfg.VirtualNode)
	if cfg.VirtualNode.RegisterNode {
		if err := reg.Ensure(ctx, localEP.Annotations); err != nil {
			return fmt.Errorf("register virtual node: %w", err)
		}
		defer func() {
			cleanCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			log.Printf("deregistering virtual node %s...", cfg.VirtualNode.Name)
			if cerr := reg.Cleanup(cleanCtx); cerr != nil {
				log.Printf("virtual node cleanup error: %v", cerr)
			}
		}()
	}

	var preferredSrc netip.Addr
	if cfg.VirtualNode.ReturnIP != "" {
		if parsed, perr := netip.ParseAddr(cfg.VirtualNode.ReturnIP); perr == nil {
			preferredSrc = parsed
		}
	}
	ipvsPlane := serviceplane.NewIPVSPlane(cfg.ServicePlane.IPVS, preferredSrc, nil)
	defer func() {
		if cerr := ipvsPlane.Cleanup(); cerr != nil {
			log.Printf("ipvs cleanup error: %v", cerr)
		}
	}()
	proxyPlane := serviceplane.NewProxySyncPlane(cfg.ServicePlane.ProxySync)
	dnsFwd := serviceplane.NewDNSForwarder(cfg.ServicePlane.DNSForward)
	if cfg.ServicePlane.DNSForward.Enabled {
		go func() {
			if err := dnsFwd.Run(ctx); err != nil {
				log.Printf("dns forwarder exited: %v", err)
			}
		}()
	}

	srv := &http.Server{Addr: cfg.Health.ListenAddr, Handler: hState.Handler()}
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("health server error: %v", err)
		}
	}()
	defer func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
	}()

	factory := informers.NewSharedInformerFactory(client, cfg.Cluster.ResyncPeriod)
	nodeInf := factory.Core().V1().Nodes()
	svcInf := factory.Core().V1().Services()
	esInf := factory.Discovery().V1().EndpointSlices()

	triggerCh := make(chan struct{}, 1)
	trigger := func() {
		select {
		case triggerCh <- struct{}{}:
		default:
		}
	}
	handler := cache.ResourceEventHandlerFuncs{
		AddFunc:    func(any) { trigger() },
		UpdateFunc: func(_, _ any) { trigger() },
		DeleteFunc: func(any) { trigger() },
	}
	_, _ = nodeInf.Informer().AddEventHandler(handler)
	_, _ = svcInf.Informer().AddEventHandler(handler)
	_, _ = esInf.Informer().AddEventHandler(handler)

	factory.Start(ctx.Done())
	if !cache.WaitForCacheSync(ctx.Done(), nodeInf.Informer().HasSynced, svcInf.Informer().HasSynced, esInf.Informer().HasSynced) {
		return errors.New("timed out waiting for informer cache sync")
	}
	hState.SetSynced(true)

	reconcileAll := func() {
		var errs error
		nodes, err := nodeInf.Lister().List(labels.Everything())
		if err != nil {
			errs = errors.Join(errs, err)
		} else {
			active := 0
			for _, n := range nodes {
				if n.Name == cfg.VirtualNode.Name {
					continue
				}
				ok, rerr := drv.ReconcilePeer(ctx, n)
				if rerr != nil {
					errs = errors.Join(errs, rerr)
				} else if ok {
					active++
				}
			}
			hState.SetPeersCount(active)
		}

		svcs, err := svcInf.Lister().List(labels.Everything())
		if err != nil {
			errs = errors.Join(errs, err)
		}
		slicesList, err := esInf.Lister().List(labels.Everything())
		if err != nil {
			errs = errors.Join(errs, err)
		}
		if err == nil {
			endpoints := serviceplane.BuildEndpoints(svcs, slicesList, safetyGuard)
			if serr := ipvsPlane.Sync(ctx, endpoints); serr != nil {
				errs = errors.Join(errs, serr)
			}
			if perr := proxyPlane.Sync(ctx, endpoints); perr != nil {
				errs = errors.Join(errs, perr)
			}
			hState.SetServicesCount(len(endpoints))
		}
		if herr := drv.Healthy(); herr != nil {
			errs = errors.Join(errs, herr)
		}
		hState.RecordReconcile(errs)
		if errs != nil {
			log.Printf("reconcile warning: %v", errs)
		}
	}

	reconcileAll()
	log.Printf("basalt-net-bridge ready: vnode=%s driver=%s health=%s", cfg.VirtualNode.Name, drv.Name(), cfg.Health.ListenAddr)

	ticker := time.NewTicker(cfg.VirtualNode.HeartbeatInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-triggerCh:
			reconcileAll()
		case <-ticker.C:
			if cfg.VirtualNode.RegisterNode {
				if err := reg.Ensure(ctx, localEP.Annotations); err != nil {
					hState.RecordReconcile(err)
					log.Printf("virtual node heartbeat error: %v", err)
					continue
				}
			}
			reconcileAll()
		}
	}
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
