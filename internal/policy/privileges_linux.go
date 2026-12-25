package policy

import (
	"errors"
	"fmt"
	"runtime"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

var capabilityNumbers = map[string]uintptr{
	"CAP_KILL": unix.CAP_KILL, "CAP_NET_ADMIN": unix.CAP_NET_ADMIN, "CAP_NET_BIND_SERVICE": unix.CAP_NET_BIND_SERVICE,
	"CAP_NET_RAW": unix.CAP_NET_RAW, "CAP_SETGID": unix.CAP_SETGID, "CAP_SETUID": unix.CAP_SETUID,
}

func DropPrivileges() error                    { return dropPrivileges(false, nil) }
func DropPrivilegesWithCaps(keep []string) error { return dropPrivileges(false, keep) }
func DropProcessPrivileges() error             { return DropProcessPrivilegesWithCaps(nil) }

func DropProcessPrivilegesWithCaps(keep []string) error {
	if err := unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0); err != nil {
		return err
	}
	return dropPrivileges(true, keep)
}

func dropPrivileges(allThreads bool, keep []string) error {
	normalized, err := NormalizeCapabilities(keep)
	if err != nil {
		return err
	}
	keepNums, keepSet := make([]uintptr, 0, len(normalized)), make(map[uintptr]bool, len(normalized))
	for _, name := range normalized {
		num, ok := capabilityNumbers[name]
		if !ok {
			return fmt.Errorf("unmapped Linux capability %q", name)
		}
		keepNums, keepSet[num] = append(keepNums, num), true
	}
	prctl := unix.Prctl
	if allThreads {
		prctl = func(op int, a, b, c, d uintptr) error {
			if _, _, errno := syscall.AllThreadsSyscall6(unix.SYS_PRCTL, uintptr(op), a, b, c, d, 0); errno != 0 {
				return errno
			}
			return nil
		}
	}
	if err := prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return err
	}
	for c := uintptr(0); ; c++ {
		if _, err := unix.PrctlRetInt(unix.PR_CAPBSET_READ, c, 0, 0, 0); errors.Is(err, unix.EINVAL) {
			break
		} else if err != nil {
			return err
		}
		if !keepSet[c] {
			if err := prctl(unix.PR_CAPBSET_DROP, c, 0, 0, 0); err != nil {
				return err
			}
		}
	}
	header := unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}
	var data [2]unix.CapUserData
	for _, c := range keepNums {
		bit := uint32(1) << (c % 32)
		data[c/32].Effective |= bit
		data[c/32].Permitted |= bit
		data[c/32].Inheritable |= bit
	}
	if !allThreads {
		if err := unix.Capset(&header, &data[0]); err != nil {
			return err
		}
	} else {
		_, _, errno := syscall.AllThreadsSyscall(unix.SYS_CAPSET, uintptr(unsafe.Pointer(&header)), uintptr(unsafe.Pointer(&data[0])), 0)
		runtime.KeepAlive(&header)
		runtime.KeepAlive(&data)
		if errno != 0 {
			return errno
		}
	}
	if err := prctl(unix.PR_CAP_AMBIENT, unix.PR_CAP_AMBIENT_CLEAR_ALL, 0, 0, 0); err != nil {
		return err
	}
	for _, c := range keepNums {
		if err := prctl(unix.PR_CAP_AMBIENT, unix.PR_CAP_AMBIENT_RAISE, c, 0, 0); err != nil {
			return err
		}
	}
	return nil
}
