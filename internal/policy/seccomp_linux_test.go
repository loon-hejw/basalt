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

func TestResidentPrivilegeDrop(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("requires CAP_SETPCAP")
	}
	if _, _, errno := syscall.AllThreadsSyscall(unix.SYS_GETPID, 0, 0, 0); errno != 0 {
		t.Skip("requires the static helper build")
	}
	const child = "LIKEDOCKER_TEST_RESIDENT_CHILD"
	if os.Getenv(child) != "1" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestResidentPrivilegeDrop$")
		cmd.Env = append(os.Environ(), child+"=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		return
	}
	runtime.LockOSThread()
	if err := DropProcessPrivileges(); err != nil {
		t.Fatal(err)
	}
	if err := RestrictSyscalls(); err != nil {
		t.Fatal(err)
	}
	dumpable, err := unix.PrctlRetInt(unix.PR_GET_DUMPABLE, 0, 0, 0, 0)
	if err != nil || dumpable != 0 {
		t.Fatalf("dumpable=%d: %v", dumpable, err)
	}
}

func TestSeccompDefaultAction(t *testing.T) {
	// Install the irreversible filter in a child dedicated to this test.
	const helper = "LIKEDOCKER_TEST_SECCOMP_CHILD"
	if os.Getenv(helper) != "1" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestSeccompDefaultAction$")
		cmd.Env = append(os.Environ(), helper+"=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("filtered process: %s: %v", out, err)
		}
		return
	}
	runtime.LockOSThread()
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
	// An unassigned syscall goes through the same default as new kernel APIs.
	_, _, errno := unix.RawSyscall(0x3ffffffe, 0, 0, 0)
	if errno != unix.EPERM {
		t.Fatal("unexpected default action", errno)
	}
}

func TestBuildSeccompFilterSocketFamilies(t *testing.T) {
	const equal = unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K
	const ret = unix.BPF_RET | unix.BPF_K
	const deny = unix.SECCOMP_RET_ERRNO | uint32(unix.EPERM)

	for _, extra := range [][]uint32{
		nil,
		{unix.AF_NETLINK},
		{unix.AF_NETLINK, unix.AF_PACKET},
	} {
		f := buildSeccompFilter(unix.AUDIT_ARCH_AARCH64, extra)
		// Instruction 14 is SYS_SOCKETPAIR.
		sp := f[14]
		if sp.Code != equal || sp.K != unix.SYS_SOCKETPAIR {
			t.Fatalf("unexpected socketpair instruction at 14: %+v", sp)
		}
		firstCommon := 14 + 1 + int(sp.Jf)
		if f[firstCommon].Code != equal || f[firstCommon].K != commonSyscalls[0].number {
			t.Fatalf("socketpair false jump landed on %+v, want %+v", f[firstCommon], commonSyscalls[0])
		}
		allowIdx := firstCommon - 1
		denyIdx := firstCommon - 2
		if f[denyIdx].Code != ret || f[denyIdx].K != deny {
			t.Fatalf("expected deny at %d, got %+v", denyIdx, f[denyIdx])
		}
		if f[allowIdx].Code != ret || f[allowIdx].K != unix.SECCOMP_RET_ALLOW {
			t.Fatalf("expected allow at %d, got %+v", allowIdx, f[allowIdx])
		}
		// Check each family jump lands exactly on allowIdx.
		for idx := 16; idx < denyIdx; idx++ {
			target := idx + 1 + int(f[idx].Jt)
			if target != allowIdx {
				t.Fatalf("family check at %d jumped to %d, want %d", idx, target, allowIdx)
			}
		}
	}
}

func TestDropPrivilegesWithCapsAndSeccomp(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("requires root")
	}
	const helper = "LIKEDOCKER_TEST_CAP_SECCOMP_CHILD"
	if os.Getenv(helper) != "1" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestDropPrivilegesWithCapsAndSeccomp$")
		cmd.Env = append(os.Environ(), helper+"=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("cap/seccomp child: %s: %v", out, err)
		}
		return
	}
	runtime.LockOSThread()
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
	const wantMask = "0000000000003000" // (1<<12) | (1<<13)
	for _, field := range []string{"CapEff:", "CapPrm:", "CapBnd:", "CapAmb:"} {
		found := false
		for line := range strings.SplitSeq(string(status), "\n") {
			if strings.HasPrefix(line, field) {
				if strings.TrimSpace(strings.TrimPrefix(line, field)) != wantMask {
					t.Fatalf("%s mismatch: %q (want %s)", field, line, wantMask)
				}
				found = true
			}
		}
		if !found {
			t.Fatalf("missing %s in /proc/self/status", field)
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
