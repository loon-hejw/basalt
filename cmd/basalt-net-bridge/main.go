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
	"github.com/hejw/basalt/cmd/basalt-net-bridge/internal/slb"
	"github.com/hejw/basalt/cmd/basalt-net-bridge/internal/vnode"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/clientcmd"
)

const version = "0.2.0"

const slbUsage = `Basalt SLB — Kubernetes Front-end External Load Balancer & Virtual Network Node

Usage:
  basalt-slb init   [--vip IP] [--interface IFACE] [--vnode NAME] [--cni auto|...] [--out DIR]
  basalt-slb check  --config FILE
  basalt-slb doctor [--config FILE]
  basalt-slb status [--addr http://127.0.0.1:19090] [--json]
  basalt-slb serve  --config FILE [--dry-run]
  basalt-slb version`

func run() error {
	args := os.Args[1:]
	if len(args) > 0 {
		switch args[0] {
		case "help", "-h", "--help":
			fmt.Println(slbUsage)
			return nil
		case "version":
			fmt.Println("basalt-slb", version)
			return nil
		case "init":
			return runInit(args[1:])
		case "check":
			return runCheck(args[1:])
		case "doctor":
			return runDoctor(args[1:])
		case "status":
			return runStatus(args[1:])
		case "serve":
			return runServe(args[1:])
		}
	}
	return runServe(args)
}

func runInit(args []string) error {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	var opts slb.InitOptions
	fs.StringVar(&opts.VIP, "vip", "10.216.8.88", "Keepalived virtual IP address")
	fs.StringVar(&opts.Interface, "interface", "eth0", "host network interface for VRRP/VIP")
	fs.StringVar(&opts.VNodeName, "vnode", "basalt-slb-1", "Kubernetes virtual node name")
	fs.StringVar(&opts.PublicIP, "public-ip", "10.216.8.11", "SLB node routable host IP")
	fs.StringVar(&opts.ReturnCIDR, "return-cidr", "10.42.254.0/25", "dedicated return CIDR for this SLB node")
	fs.StringVar(&opts.ReturnIP, "return-ip", "10.42.254.1", "source return IP within return-cidr")
	fs.StringVar(&opts.CNIDriver, "cni", "auto", "CNI driver (auto, flannel-vxlan, calico-vxlan, bgp-bird, wireguard, cilium-external, kubeovn-gateway)")
	fs.StringVar(&opts.Kubeconfig, "kubeconfig", "/etc/basalt-slb/kubeconfig", "kubeconfig path on the SLB node")
	fs.StringVar(&opts.HealthAddr, "health-addr", "127.0.0.1:19090", "health/metrics listen address")
	fs.StringVar(&opts.OutDir, "out", "./slb-bundle", "output directory for generated SLB files")
	fs.BoolVar(&opts.Force, "force", false, "overwrite existing files")
	if err := fs.Parse(args); err != nil {
		return err
	}
	written, err := slb.GenerateBundle(opts)
	if err != nil {
		return err
	}
	fmt.Printf("Generated Basalt SLB bundle in %s:\n", opts.OutDir)
	for _, f := range written {
		fmt.Printf("  - %s\n", f)
	}
	return nil
}

func runCheck(args []string) error {
	fs := flag.NewFlagSet("check", flag.ContinueOnError)
	cfgPath := fs.String("config", "/etc/basalt-slb/slb.yaml", "path to SLB YAML config")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	hostSubnets, _ := guard.DiscoverHostSubnets(cfg.CNI.VXLAN.Interface, cfg.ServicePlane.IPVS.DummyInterface, cfg.CNI.WireGuard.Interface)
	if _, err := guard.New(cfg.Scope, hostSubnets); err != nil {
		return err
	}
	fmt.Printf("config valid: vnode=%s driver=%s rtprot=%d\n", cfg.VirtualNode.Name, cfg.CNI.Driver, cfg.Scope.RouteProtocol)
	return nil
}

func runDoctor(args []string) error {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	cfgPath := fs.String("config", "", "optional path to SLB YAML config")
	if err := fs.Parse(args); err != nil {
		return err
	}
	return slb.RunDoctor(os.Stdout, *cfgPath)
}

func runStatus(args []string) error {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	addr := fs.String("addr", "http://127.0.0.1:19090", "running basalt-slb health listen address")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	st, err := slb.FetchStatus(context.Background(), *addr, nil)
	if err != nil {
		return err
	}
	return slb.WriteStatus(os.Stdout, st, *asJSON)
}

func runServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	cfgPath := fs.String("config", "/etc/basalt-slb/slb.yaml", "path to basalt-slb YAML config")
	dryRun := fs.Bool("dry-run", false, "validate config and exit")
	showVersion := fs.Bool("version", false, "print version and exit")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *showVersion {
		fmt.Println("basalt-slb", version)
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
	if err := guard.CleanupOwnedRoutes(safetyGuard.RouteProtocol()); err != nil {
		log.Printf("warning: stale route cleanup: %v", err)
	}

	drv, err := cni.Open(driverName, cfg)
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

	preferredSrc, _ := netip.ParseAddr(cfg.VirtualNode.ReturnIP)
	ipvsPlane := serviceplane.NewIPVSPlane(cfg.ServicePlane.IPVS, preferredSrc, nil)
	defer func() {
		if cerr := ipvsPlane.Cleanup(); cerr != nil {
			log.Printf("ipvs cleanup error: %v", cerr)
		}
	}()
	proxyPlane := serviceplane.NewProxySyncPlane(cfg.ServicePlane.ProxySync)
	if cfg.ServicePlane.DNSForward.Enabled {
		go func() {
			if err := serviceplane.NewDNSForwarder(cfg.ServicePlane.DNSForward).Run(ctx); err != nil {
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
	nodeInf, svcInf, esInf := factory.Core().V1().Nodes(), factory.Core().V1().Services(), factory.Discovery().V1().EndpointSlices()
	triggerCh := make(chan struct{}, 1)
	trigger := func() {
		select {
		case triggerCh <- struct{}{}:
		default:
		}
	}
	handler := cache.ResourceEventHandlerFuncs{
		AddFunc: func(any) { trigger() }, UpdateFunc: func(_, _ any) { trigger() }, DeleteFunc: func(any) { trigger() },
	}
	for _, inf := range []cache.SharedIndexInformer{nodeInf.Informer(), svcInf.Informer(), esInf.Informer()} {
		_, _ = inf.AddEventHandler(handler)
	}
	factory.Start(ctx.Done())
	if !cache.WaitForCacheSync(ctx.Done(), nodeInf.Informer().HasSynced, svcInf.Informer().HasSynced, esInf.Informer().HasSynced) {
		return errors.New("timed out waiting for informer cache sync")
	}
	hState.SetSynced(true)

	reconcileAll := func() {
		var errs error
		if nodes, err := nodeInf.Lister().List(labels.Everything()); err != nil {
			errs = errors.Join(errs, err)
		} else {
			active := 0
			for _, n := range nodes {
				if n.Name == cfg.VirtualNode.Name {
					continue
				}
				if ok, rerr := drv.ReconcilePeer(ctx, n); rerr != nil {
					errs = errors.Join(errs, rerr)
				} else if ok {
					active++
				}
			}
			hState.SetPeersCount(active)
		}
		svcs, err1 := svcInf.Lister().List(labels.Everything())
		slicesList, err2 := esInf.Lister().List(labels.Everything())
		if errs = errors.Join(errs, err1, err2); err1 == nil && err2 == nil {
			endpoints := serviceplane.BuildEndpoints(svcs, slicesList, safetyGuard)
			errs = errors.Join(errs, ipvsPlane.Sync(ctx, endpoints), proxyPlane.Sync(ctx, endpoints))
			hState.SetServicesCount(len(endpoints))
		}
		errs = errors.Join(errs, drv.Healthy())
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
