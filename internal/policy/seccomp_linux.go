package policy

import (
	"errors"
	"fmt"
	"runtime"
	"slices"
	"unsafe"

	"golang.org/x/sys/unix"
)

type syscallRule struct {
	name   string
	number uint32
}

// SyscallNames lists the native unconditional workload syscalls for OCI profiles.
// Socket families and namespace creation have separate argument filters.
func SyscallNames() []string {
	names := make([]string, 0, len(commonSyscalls)+len(archSyscalls))
	for _, rules := range [][]syscallRule{commonSyscalls, archSyscalls} {
		for _, rule := range rules {
			names = append(names, rule.name)
		}
	}
	return names
}

// RestrictSyscalls installs the workload allowlist on every thread.
// Its descendants inherit the filter across clone and exec.
func RestrictSyscalls() error {
	return RestrictSyscallsWithCaps(nil)
}

// RestrictSyscallsWithCaps installs the workload allowlist on every thread and
// permits only the minimal extra socket families required by the granted
// network capabilities (AF_NETLINK for CAP_NET_ADMIN/CAP_NET_RAW, AF_PACKET for
// CAP_NET_RAW).
func RestrictSyscallsWithCaps(keep []string) error {
	normalized, err := NormalizeCapabilities(keep)
	if err != nil {
		return err
	}
	arch := uint32(unix.AUDIT_ARCH_AARCH64)
	switch runtime.GOARCH {
	case "amd64":
		arch = unix.AUDIT_ARCH_X86_64
	case "arm64":
	default:
		return errors.New("the native Linux release supports amd64 and arm64")
	}
	var extraFamilies []uint32
	if slices.Contains(normalized, "CAP_NET_ADMIN") || slices.Contains(normalized, "CAP_NET_RAW") {
		extraFamilies = append(extraFamilies, unix.AF_NETLINK)
	}
	if slices.Contains(normalized, "CAP_NET_RAW") {
		extraFamilies = append(extraFamilies, unix.AF_PACKET)
	}
	filter := buildSeccompFilter(arch, extraFamilies)

	program := unix.SockFprog{Len: uint16(len(filter)), Filter: &filter[0]}
	tid, _, errno := unix.Syscall(unix.SYS_SECCOMP, unix.SECCOMP_SET_MODE_FILTER, unix.SECCOMP_FILTER_FLAG_TSYNC, uintptr(unsafe.Pointer(&program)))
	runtime.KeepAlive(&program)
	runtime.KeepAlive(filter)
	if errno != 0 {
		return errno
	}
	if tid != 0 {
		return fmt.Errorf("seccomp synchronization failed on thread %d", tid)
	}
	return nil
}

func buildSeccompFilter(arch uint32, extraFamilies []uint32) []unix.SockFilter {
	const load = unix.BPF_LD | unix.BPF_W | unix.BPF_ABS
	const equal = unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K
	const ret = unix.BPF_RET | unix.BPF_K
	const deny = unix.SECCOMP_RET_ERRNO | uint32(unix.EPERM)
	families := append([]uint32{unix.AF_UNIX, unix.AF_INET, unix.AF_INET6}, extraFamilies...)

	filter := []unix.SockFilter{
		{Code: load, K: 4}, // seccomp_data.arch
		{Code: equal, K: arch, Jt: 1},
		{Code: ret, K: unix.SECCOMP_RET_KILL_PROCESS},
		{Code: load, K: 0}, // syscall number
		{Code: unix.BPF_JMP | unix.BPF_JSET | unix.BPF_K, K: 0x40000000, Jf: 1}, // x32 ABI
		{Code: ret, K: deny},
		// libc can fall back to clone, whose flags are directly inspectable.
		{Code: equal, K: unix.SYS_CLONE3, Jf: 1},
		{Code: ret, K: unix.SECCOMP_RET_ERRNO | uint32(unix.ENOSYS)},
		{Code: equal, K: unix.SYS_CLONE, Jf: 4},
		{Code: load, K: 16},
		{Code: unix.BPF_JMP | unix.BPF_JSET | unix.BPF_K, K: unix.CLONE_NEWUSER | unix.CLONE_NEWPID | unix.CLONE_NEWNS | unix.CLONE_NEWNET | unix.CLONE_NEWUTS | unix.CLONE_NEWIPC | unix.CLONE_NEWCGROUP, Jf: 1},
		{Code: ret, K: deny},
		{Code: ret, K: unix.SECCOMP_RET_ALLOW},
		{Code: equal, K: unix.SYS_SOCKET, Jt: 1},
		{Code: equal, K: unix.SYS_SOCKETPAIR, Jf: uint8(len(families) + 3)},
		{Code: load, K: 16},
	}
	for i, fam := range families {
		filter = append(filter, unix.SockFilter{Code: equal, K: fam, Jt: uint8(len(families) - i)})
	}
	filter = append(filter,
		unix.SockFilter{Code: ret, K: deny},
		unix.SockFilter{Code: ret, K: unix.SECCOMP_RET_ALLOW},
	)
	for _, calls := range [][]syscallRule{commonSyscalls, archSyscalls} {
		for _, call := range calls {
			filter = append(filter, unix.SockFilter{Code: equal, K: call.number, Jf: 1}, unix.SockFilter{Code: ret, K: unix.SECCOMP_RET_ALLOW})
		}
	}
	filter = append(filter, unix.SockFilter{Code: ret, K: deny})
	return filter
}
