//go:build !linux

package serviceplane

import (
	"errors"
	"net/netip"
)

type stubIPVSCommander struct{}

func defaultIPVSCommander() IPVSCommander { return stubIPVSCommander{} }

func (stubIPVSCommander) EnsureDummyInterface(string) error { return errors.New("IPVS requires Linux") }
func (stubIPVSCommander) AddDummyIP(string, netip.Addr, netip.Addr) error {
	return errors.New("IPVS requires Linux")
}
func (stubIPVSCommander) DelDummyIP(string, netip.Addr) error { return nil }
func (stubIPVSCommander) DeleteDummyInterface(string) error   { return nil }
func (stubIPVSCommander) AddService(string, netip.Addr, int32, string) error {
	return errors.New("IPVS requires Linux")
}
func (stubIPVSCommander) DelService(string, netip.Addr, int32) error { return nil }
func (stubIPVSCommander) AddDest(string, netip.Addr, int32, netip.Addr, int32, int) error {
	return errors.New("IPVS requires Linux")
}
func (stubIPVSCommander) DelDest(string, netip.Addr, int32, netip.Addr, int32) error { return nil }
