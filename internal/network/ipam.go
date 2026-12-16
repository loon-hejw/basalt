// Package network gives containers an isolated network stack: a bridge, veth
// pairs, NAT for outbound traffic, and port mapping.
package network

import (
	"fmt"
	"net"
	"os"
	"path/filepath"

	"github.com/hejw/basalt/internal/core/storage"
)

// Subnet and gateway for the default bridge network.
const (
	bridgeName    = "basalt0"
	subnetCIDR    = "172.18.0.0/16"
	gatewayIP     = "172.18.0.1"
	allocStart    = 2 // first host octet to hand out (.1 is the gateway)
	allocEndOctet = 254
)

// IPAM allocates container IPs sequentially and persists allocations to disk so
// they survive across CLI invocations (there is no daemon).
type IPAM struct {
	dir string
}

// NewIPAM returns an allocator storing its state under dir/allocations.json.
func NewIPAM(dir string) *IPAM {
	return &IPAM{dir: dir}
}

func (a *IPAM) file() string {
	return filepath.Join(a.dir, "allocations.json")
}

// load reads the id->ip map. A missing file means no allocations yet.
func (a *IPAM) load() (map[string]string, error) {
	m := map[string]string{}
	if err := storage.ReadJSON(a.file(), &m); err != nil {
		if os.IsNotExist(err) {
			return m, nil
		}
		return nil, fmt.Errorf("read allocations: %w", err)
	}
	if m == nil {
		m = map[string]string{}
	}
	return m, nil
}

func (a *IPAM) save(m map[string]string) error {
	return storage.WriteJSON(a.file(), m, 0755, 0644)
}

// Allocate hands out the lowest free IP in the subnet and records it for id.
func (a *IPAM) Allocate(id string) (string, error) {
	lock, err := storage.Lock(a.file()+".lock", false, 0755)
	if err != nil {
		return "", err
	}
	defer lock.Close()
	m, err := a.load()
	if err != nil {
		return "", err
	}
	if ip, ok := m[id]; ok {
		return ip, nil // idempotent: already allocated
	}

	used := map[string]bool{}
	for _, ip := range m {
		used[ip] = true
	}

	base := net.ParseIP(gatewayIP).To4()
	for octet := allocStart; octet <= allocEndOctet; octet++ {
		candidate := net.IPv4(base[0], base[1], base[2], byte(octet)).String()
		if !used[candidate] {
			m[id] = candidate
			// A directory sync can fail after the new allocation was renamed into place.
			return candidate, a.save(m)
		}
	}
	return "", fmt.Errorf("no free IP in subnet %s", subnetCIDR)
}

// Release frees the IP held by id. Releasing an unknown id is a no-op.
func (a *IPAM) Release(id string) error {
	lock, err := storage.Lock(a.file()+".lock", false, 0755)
	if err != nil {
		return err
	}
	defer lock.Close()
	m, err := a.load()
	if err != nil {
		return err
	}
	if _, ok := m[id]; !ok {
		return nil
	}
	delete(m, id)
	return a.save(m)
}
