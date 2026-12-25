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

const (
	bridgeName    = "basalt0"
	subnetCIDR    = "172.18.0.0/16"
	gatewayIP     = "172.18.0.1"
	allocStart    = 2
	allocEndOctet = 254
)

type IPAM struct{ dir string }

func NewIPAM(dir string) *IPAM { return &IPAM{dir: dir} }
func (a *IPAM) file() string   { return filepath.Join(a.dir, "allocations.json") }

func (a *IPAM) load() (map[string]string, error) {
	m := map[string]string{}
	if err := storage.ReadJSON(a.file(), &m); err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("read allocations: %w", err)
	}
	if m == nil {
		m = map[string]string{}
	}
	return m, nil
}

func (a *IPAM) withAllocations(fn func(map[string]string) (bool, error)) error {
	lock, err := storage.Lock(a.file()+".lock", false, 0755)
	if err != nil {
		return err
	}
	defer lock.Close()
	m, err := a.load()
	if err != nil {
		return err
	}
	dirty, err := fn(m)
	if err != nil || !dirty {
		return err
	}
	return storage.WriteJSON(a.file(), m, 0755, 0644)
}

// Allocate hands out the lowest free IP in the subnet and records it for id.
func (a *IPAM) Allocate(id string) (string, error) {
	var allocated string
	err := a.withAllocations(func(m map[string]string) (bool, error) {
		if ip, ok := m[id]; ok {
			allocated = ip
			return false, nil
		}
		used := make(map[string]bool, len(m))
		for _, ip := range m {
			used[ip] = true
		}
		base := net.ParseIP(gatewayIP).To4()
		for octet := allocStart; octet <= allocEndOctet; octet++ {
			if c := net.IPv4(base[0], base[1], base[2], byte(octet)).String(); !used[c] {
				m[id], allocated = c, c
				return true, nil
			}
		}
		return false, fmt.Errorf("no free IP in subnet %s", subnetCIDR)
	})
	return allocated, err
}

// Release frees the IP held by id. Releasing an unknown id is a no-op.
func (a *IPAM) Release(id string) error {
	return a.withAllocations(func(m map[string]string) (bool, error) {
		if _, ok := m[id]; !ok {
			return false, nil
		}
		delete(m, id)
		return true, nil
	})
}
