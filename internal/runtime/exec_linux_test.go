package runtime

import (
	"bytes"
	"debug/elf"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

func TestForegroundHelperBuild(t *testing.T) {
	exe, err := os.Open("/proc/self/exe")
	if err != nil {
		t.Fatal(err)
	}
	defer exe.Close()
	for _, mode := range []string{"1", "", "unknown"} {
		if err := checkForegroundHelper(exe, mode); err == nil || !strings.Contains(err.Error(), "fs.suid_dumpable") {
			t.Fatalf("suid_dumpable %q: %v", mode, err)
		}
	}
	_, _, errno := syscall.AllThreadsSyscall(unix.SYS_GETPID, 0, 0, 0)
	err = checkForegroundHelper(exe, "0")
	if errno != 0 {
		if !errors.Is(err, errno) {
			t.Fatalf("expected thread-state preflight failure %v, got %v", errno, err)
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	if loader, err := os.Open("/bin/sh"); err == nil {
		defer loader.Close()
		binary, err := elf.NewFile(loader)
		if err != nil {
			t.Skip("system shell is not ELF")
		}
		for _, p := range binary.Progs {
			if p.Type == elf.PT_INTERP && checkForegroundHelper(loader, "2") == nil {
				t.Fatal("accepted dynamic helper")
			}
		}
	}
}

func TestForegroundHelperEntry(t *testing.T) {
	const probe = "BASALT_TEST_EXEC_DUMP_MODE"
	if want := os.Getenv(probe); want != "" {
		mode, err := unix.PrctlRetInt(unix.PR_GET_DUMPABLE, 0, 0, 0, 0)
		if err != nil || strconv.Itoa(mode) != want {
			t.Fatalf("initial dump mode %d, want %s: %v", mode, want, err)
		}
		if cwd, err := os.Getwd(); err != nil || cwd != "/" {
			t.Fatalf("initial cwd %q: %v", cwd, err)
		}
		flags, err := unix.FcntlInt(3, unix.F_GETFL, 0)
		if err != nil || flags&unix.O_PATH == 0 {
			t.Fatalf("executable fd flags %#x: %v", flags, err)
		}
		var st unix.Stat_t
		if err := unix.Fstat(execControlFD, &st); err != nil || st.Mode&unix.S_IFMT != unix.S_IFIFO {
			t.Fatalf("control fd mode %#o: %v", st.Mode, err)
		}
		fds, err := os.ReadDir("/proc/self/fd")
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range fds {
			fd, err := strconv.Atoi(f.Name())
			if err == nil && unix.Fstat(fd, &st) == nil && st.Mode&unix.S_IFMT == unix.S_IFDIR {
				t.Fatalf("inherited directory fd %d", fd)
			}
		}
		return
	}
	if os.Geteuid() != 0 {
		t.Skip("requires root and Linux namespaces")
	}
	if _, _, errno := syscall.AllThreadsSyscall(unix.SYS_GETPID, 0, 0, 0); errno != 0 {
		t.Skip("requires the static build")
	}
	mode, err := os.ReadFile("/proc/sys/fs/suid_dumpable")
	if err != nil {
		t.Fatal(err)
	}
	hostMode := strings.TrimSpace(string(mode))
	exe, err := sealedForegroundHelper()
	if hostMode != "0" && hostMode != "2" {
		if err == nil || !strings.Contains(err.Error(), "fs.suid_dumpable") {
			t.Fatalf("restricted exec under fs.suid_dumpable=%q: %v", hostMode, err)
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	defer exe.Close()
	image, err := os.Open(fmt.Sprintf("/proc/self/fd/%d", exe.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	defer image.Close()
	info, err := image.Stat()
	if err != nil {
		t.Fatal(err)
	}
	seals, err := unix.FcntlInt(image.Fd(), unix.F_GET_SEALS, 0)
	const wantSeals = unix.F_SEAL_WRITE | unix.F_SEAL_SHRINK | unix.F_SEAL_GROW | unix.F_SEAL_SEAL
	if err != nil || seals&wantSeals != wantSeals || info.Mode().Perm() != 0711 || info.Sys().(*syscall.Stat_t).Uid != 0 {
		t.Fatalf("helper mode %s, seals %#x: %v", info.Mode(), seals, err)
	}

	target := exec.Command("sleep", "60")
	target.Dir = "/"
	target.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags:  unix.CLONE_NEWUSER | unix.CLONE_NEWPID | unix.CLONE_NEWNS | unix.CLONE_NEWUTS | unix.CLONE_NEWIPC | unix.CLONE_NEWNET,
		UidMappings: serviceMap(200000), GidMappings: serviceMap(200000), Credential: &syscall.Credential{NoSetGroups: true},
	}
	if err := target.Start(); err != nil {
		if errors.Is(err, unix.EPERM) {
			t.Skipf("namespace creation unavailable: %v", err)
		}
		t.Fatal(err)
	}
	defer func() { target.Process.Kill(); target.Wait() }()
	proc, err := os.Open(fmt.Sprintf("/proc/%d", target.Process.Pid))
	if err != nil {
		t.Fatal(err)
	}
	defer proc.Close()
	cmd := foregroundCommand(proc, exe, []string{"-test.run=^TestForegroundHelperEntry$"})
	cmd.Env = []string{probe + "=" + hostMode}
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	if err := runForegroundExec(cmd); err != nil {
		t.Fatalf("exec probe: %v\n%s", err, &output)
	}
}
