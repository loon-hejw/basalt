//go:build !linux

package guard

import "net/netip"

func DiscoverHostSubnets(_ ...string) ([]netip.Prefix, error) { return nil, nil }
func CleanupOwnedRoutes(_ int) error                           { return nil }
