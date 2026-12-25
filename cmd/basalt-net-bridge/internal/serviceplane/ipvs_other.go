//go:build !linux

package serviceplane

import (
	"errors"
	"net/netip"
)

var errIPVSRequiresLinux = errors.New("IPVS requires Linux")

type stubIPVSCommander struct{}

func defaultIPVSCommander() IPVSCommander                                               { return stubIPVSCommander{} }
func (stubIPVSCommander) EnsureDummyInterface(string) error                             { return errIPVSRequiresLinux }
func (stubIPVSCommander) AddDummyIP(string, netip.Addr, netip.Addr) error               { return errIPVSRequiresLinux }
func (stubIPVSCommander) DelDummyIP(string, netip.Addr) error                           { return nil }
func (stubIPVSCommander) DeleteDummyInterface(string) error                             { return nil }
func (stubIPVSCommander) AddService(string, netip.Addr, int32, string) error            { return errIPVSRequiresLinux }
func (stubIPVSCommander) DelService(string, netip.Addr, int32) error                    { return nil }
func (stubIPVSCommander) AddDest(string, netip.Addr, int32, netip.Addr, int32, int) error { return errIPVSRequiresLinux }
func (stubIPVSCommander) DelDest(string, netip.Addr, int32, netip.Addr, int32) error    { return nil }
