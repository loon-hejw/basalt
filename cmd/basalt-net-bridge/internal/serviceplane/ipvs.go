package serviceplane

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"sync"

	"github.com/hejw/basalt/cmd/basalt-net-bridge/internal/config"
)

type ipvsServiceKey struct {
	Proto string
	IP    netip.Addr
	Port  int32
}

type ipvsBackendKey struct {
	IP   netip.Addr
	Port int32
}

// IPVSCommander abstracts ipvsadm and kube-ipvs0 dummy-interface operations so
// incremental diff reconciliation is 100% unit-testable on any OS.
type IPVSCommander interface {
	EnsureDummyInterface(name string) error
	AddDummyIP(iface string, ip, preferredSrc netip.Addr) error
	DelDummyIP(iface string, ip netip.Addr) error
	DeleteDummyInterface(name string) error
	AddService(proto string, ip netip.Addr, port int32, scheduler string) error
	DelService(proto string, ip netip.Addr, port int32) error
	AddDest(proto string, vip netip.Addr, vport int32, rip netip.Addr, rport int32, weight int) error
	DelDest(proto string, vip netip.Addr, vport int32, rip netip.Addr, rport int32) error
}

type IPVSPlane struct {
	cfg          config.IPVSConfig
	preferredSrc netip.Addr
	cmd          IPVSCommander

	mu       sync.Mutex
	inited   bool
	ownedIPs map[netip.Addr]bool
	services map[ipvsServiceKey]map[ipvsBackendKey]bool
}

func NewIPVSPlane(cfg config.IPVSConfig, preferredSrc netip.Addr, cmd IPVSCommander) *IPVSPlane {
	if cmd == nil {
		cmd = defaultIPVSCommander()
	}
	return &IPVSPlane{
		cfg:          cfg,
		preferredSrc: preferredSrc,
		cmd:          cmd,
		ownedIPs:     map[netip.Addr]bool{},
		services:     map[ipvsServiceKey]map[ipvsBackendKey]bool{},
	}
}

func (p *IPVSPlane) Sync(_ context.Context, endpoints []ServiceEndpoint) error {
	if !p.cfg.Enabled {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.inited {
		if err := p.cmd.EnsureDummyInterface(p.cfg.DummyInterface); err != nil {
			return fmt.Errorf("ensure %s: %w", p.cfg.DummyInterface, err)
		}
		p.inited = true
	}

	desiredIPs := map[netip.Addr]bool{}
	desiredSvcs := map[ipvsServiceKey]map[ipvsBackendKey]bool{}
	for _, ep := range endpoints {
		desiredIPs[ep.ClusterIP] = true
		for _, sp := range ep.Ports {
			sk := ipvsServiceKey{Proto: sp.Protocol, IP: ep.ClusterIP, Port: sp.Port}
			backends := map[ipvsBackendKey]bool{}
			for _, b := range sp.Backends {
				backends[ipvsBackendKey{IP: b.IP, Port: b.Port}] = true
			}
			desiredSvcs[sk] = backends
		}
	}

	var errs error
	// 1. Add missing ClusterIPs on kube-ipvs0.
	for ip := range desiredIPs {
		if !p.ownedIPs[ip] {
			if err := p.cmd.AddDummyIP(p.cfg.DummyInterface, ip, p.preferredSrc); err != nil {
				errs = errors.Join(errs, err)
				continue
			}
			p.ownedIPs[ip] = true
		}
	}
	// 2. Add/update desired IPVS services and destinations.
	for sk, wantBackends := range desiredSvcs {
		curBackends, exists := p.services[sk]
		if !exists {
			if err := p.cmd.AddService(sk.Proto, sk.IP, sk.Port, p.cfg.Scheduler); err != nil {
				errs = errors.Join(errs, err)
				continue
			}
			curBackends = map[ipvsBackendKey]bool{}
			p.services[sk] = curBackends
		}
		for bk := range wantBackends {
			if !curBackends[bk] {
				if err := p.cmd.AddDest(sk.Proto, sk.IP, sk.Port, bk.IP, bk.Port, 1); err != nil {
					errs = errors.Join(errs, err)
					continue
				}
				curBackends[bk] = true
			}
		}
		for bk := range curBackends {
			if !wantBackends[bk] {
				if err := p.cmd.DelDest(sk.Proto, sk.IP, sk.Port, bk.IP, bk.Port); err != nil {
					errs = errors.Join(errs, err)
					continue
				}
				delete(curBackends, bk)
			}
		}
	}
	// 3. Remove deleted IPVS services.
	for sk := range p.services {
		if _, keep := desiredSvcs[sk]; !keep {
			if err := p.cmd.DelService(sk.Proto, sk.IP, sk.Port); err != nil {
				errs = errors.Join(errs, err)
				continue
			}
			delete(p.services, sk)
		}
	}
	// 4. Remove obsolete ClusterIPs from kube-ipvs0.
	for ip := range p.ownedIPs {
		if !desiredIPs[ip] {
			if err := p.cmd.DelDummyIP(p.cfg.DummyInterface, ip); err != nil {
				errs = errors.Join(errs, err)
				continue
			}
			delete(p.ownedIPs, ip)
		}
	}
	return errs
}

func (p *IPVSPlane) Cleanup() error {
	if !p.cfg.Enabled {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	var errs error
	for sk := range p.services {
		errs = errors.Join(errs, p.cmd.DelService(sk.Proto, sk.IP, sk.Port))
	}
	p.services = map[ipvsServiceKey]map[ipvsBackendKey]bool{}
	p.ownedIPs = map[netip.Addr]bool{}
	if p.inited {
		errs = errors.Join(errs, p.cmd.DeleteDummyInterface(p.cfg.DummyInterface))
		p.inited = false
	}
	return errs
}
