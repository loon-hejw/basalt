//go:build linux && (amd64 || arm64)

package policy

import (
	"errors"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

func runChild(t *testing.T, envKey, testName string) bool {
	t.Helper()
	if os.Getenv(envKey) == "1" {
		runtime.LockOSThread()
		return true
	}
	cmd := exec.Command(os.Args[0], "-test.run=^"+testName+"$")
	cmd.Env = append(os.Environ(), envKey+"=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%s: %s: %v", testName, out, err)
	}
	return false
}

func TestResidentPrivilegeDrop(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("requires CAP_SETPCAP")
	}
	if _, _, errno := syscall.AllThreadsSyscall(unix.SYS_GETPID, 0, 0, 0); errno != 0 {
		t.Skip("requires the static helper build")
	}
	if !runChild(t, "BASALT_TEST_RESIDENT_CHILD", "TestResidentPrivilegeDrop") {
		return
	}
	if err := DropProcessPrivileges(); err != nil {
		t.Fatal(err)
	}
	if err := RestrictSyscalls(); err != nil {
		t.Fatal(err)
	}
	if dumpable, err := unix.PrctlRetInt(unix.PR_GET_DUMPABLE, 0, 0, 0, 0); err != nil || dumpable != 0 {
		t.Fatalf("dumpable=%d: %v", dumpable, err)
	}
}

func TestSeccompDefaultAction(t *testing.T) {
	if !runChild(t, "BASALT_TEST_SECCOMP_CHILD", "TestSeccompDefaultAction") {
		return
	}
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		t.Fatal(err)
	}
	if err := RestrictSyscalls(); err != nil {
		t.Fatal(err)
	}
	sockets, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, fd := range sockets {
		unix.Close(fd)
	}
	if err = unix.Unshare(0); !errors.Is(err, unix.EPERM) {
		t.Fatal("unshare should be denied", err)
	}
	if _, _, errno := unix.RawSyscall(0x3ffffffe, 0, 0, 0); errno != unix.EPERM {
		t.Fatal("unexpected default action", errno)
	}
}

func TestBuildSeccompFilterSocketFamilies(t *testing.T) {
	const equal = unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K
	const ret = unix.BPF_RET | unix.BPF_K
	const deny = unix.SECCOMP_RET_ERRNO | uint32(unix.EPERM)
	for _, extra := range [][]uint32{nil, {unix.AF_NETLINK}, {unix.AF_NETLINK, unix.AF_PACKET}} {
		f := buildSeccompFilter(unix.AUDIT_ARCH_AARCH64, extra)
		sp := f[14]
		if sp.Code != equal || sp.K != unix.SYS_SOCKETPAIR {
			t.Fatalf("unexpected socketpair at 14: %+v", sp)
		}
		firstCommon := 15 + int(sp.Jf)
		if f[firstCommon].Code != equal || f[firstCommon].K != commonSyscalls[0].number {
			t.Fatalf("socketpair false jump landed on %+v", f[firstCommon])
		}
		allowIdx, denyIdx := firstCommon-1, firstCommon-2
		if f[denyIdx].Code != ret || f[denyIdx].K != deny || f[allowIdx].Code != ret || f[allowIdx].K != unix.SECCOMP_RET_ALLOW {
			t.Fatalf("unexpected deny/allow at %d/%d", denyIdx, allowIdx)
		}
		for idx := 16; idx < denyIdx; idx++ {
			if idx+1+int(f[idx].Jt) != allowIdx {
				t.Fatalf("family check at %d jumped wrong", idx)
			}
		}
	}
}

func TestDropPrivilegesWithCapsAndSeccomp(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("requires root")
	}
	if !runChild(t, "BASALT_TEST_CAP_SECCOMP_CHILD", "TestDropPrivilegesWithCapsAndSeccomp") {
		return
	}
	caps := []string{"NET_ADMIN", "NET_RAW"}
	if err := DropPrivilegesWithCaps(caps); err != nil {
		t.Fatal(err)
	}
	if err := RestrictSyscallsWithCaps(caps); err != nil {
		t.Fatal(err)
	}
	status, err := os.ReadFile("/proc/self/status")
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"CapEff:", "CapPrm:", "CapBnd:", "CapAmb:"} {
		if !strings.Contains(string(status), field+"\t0000000000003000\n") {
			t.Fatalf("%s mask mismatch in /proc/self/status", field)
		}
	}
	fd, err := unix.Socket(unix.AF_NETLINK, unix.SOCK_RAW, unix.NETLINK_ROUTE)
	if err != nil {
		t.Fatalf("AF_NETLINK socket denied: %v", err)
	}
	unix.Close(fd)
	if err := unix.Unshare(0); !errors.Is(err, unix.EPERM) {
		t.Fatalf("unshare should still be denied, got %v", err)
	}
}
