package network

import (
	"errors"
	"fmt"
	"path/filepath"
)

// Request describes the network setup a container wants.
type Request struct {
	ContainerID string
	PID         int
	Mode        string        // ModeBridge (default) or ModeNone
	Ports       []PortMapping // host->container port forwards (bridge mode only)
}

// Result reports what was set up, for persisting to container state and for
// teardown.
type Result struct {
	IP       string // container IP (empty for ModeNone)
	HostVeth string // host-side veth name (empty for ModeNone)
	DNS      string // rootless DNS forwarder IP when applicable
	Ports    []PortMapping
}

// Setup configures a container's network. For ModeBridge it ensures the bridge
// and NAT exist, allocates an IP, wires a veth pair, and installs any port
// mappings. For ModeNone it only brings up loopback inside the container netns.
// A non-nil result belongs to the caller, including when setup fails partway.
func Setup(root string, req Request) (*Result, error) {
	isMacvlan := IsMacvlanMode(req.Mode)
	if req.Mode != "" && req.Mode != ModeBridge && req.Mode != ModeHost && req.Mode != ModeNone && !isMacvlan {
		return nil, fmt.Errorf("unsupported service network %q", req.Mode)
	}
	if (req.Mode == ModeNone || req.Mode == ModeHost || isMacvlan) && len(req.Ports) > 0 {
		return nil, errors.New("port publishing requires bridge networking")
	}
	if req.Mode == ModeHost {
		return &Result{}, nil
	}
	if isMacvlan {
		cfg, _, err := ParseMacvlanMode(req.Mode)
		if err != nil {
			return nil, err
		}
		if err := SetupContainerMacvlan(req.ContainerID, req.PID, cfg); err != nil {
			return nil, err
		}
		return &Result{IP: cfg.IP}, nil
	}
	if req.Mode == ModeNone {
		if err := BringUpLoopback(req.PID); err != nil {
			return nil, err
		}
		return &Result{Ports: req.Ports}, nil
	}

	if err := EnsureBridge(); err != nil {
		return nil, err
	}
	if err := EnsureMasquerade(); err != nil {
		return nil, err
	}

	ipam := NewIPAM(filepath.Join(root, "network"))
	ip, err := ipam.Allocate(req.ContainerID)
	if ip == "" {
		return nil, err
	}
	res := &Result{IP: ip}
	if err != nil {
		return res, err
	}
	res.HostVeth, err = SetupContainerVeth(req.ContainerID, req.PID, ip)
	if err != nil {
		return res, err
	}
	for i, p := range req.Ports {
		if err := AddPortMapping(p.Host, ip, p.Container); err != nil {
			return res, fmt.Errorf("add port mapping %d:%d: %w", p.Host, p.Container, err)
		}
		res.Ports = req.Ports[:i+1]
	}
	return res, nil
}

// Teardown keeps the address reserved until its rules and veth have been removed.
func Teardown(root, containerID, hostVeth, containerIP string, ports []PortMapping) error {
	var err error
	for _, p := range ports {
		if containerIP != "" {
			err = errors.Join(err, RemovePortMapping(p.Host, containerIP, p.Container))
		}
	}
	if hostVeth != "" {
		err = errors.Join(err, TeardownVeth(hostVeth))
	}
	if err != nil || containerIP == "" {
		return err
	}
	return NewIPAM(filepath.Join(root, "network")).Release(containerID)
}
