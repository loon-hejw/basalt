package main

import (
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"syscall"

	"github.com/hejw/basalt/internal/core/netutil"
)

// Run as init in the native task's private PID and network namespaces.
func proxyExec(argv []string) (int, error) {
	if os.Getpid() != 1 || os.Geteuid() != 1000 {
		return 1, errors.New("proxy-exec requires the native task namespace")
	}
	l, err := net.Listen("tcp4", "127.0.0.1:3128")
	if err != nil {
		return 1, err
	}
	defer l.Close()
	go netutil.Forward(l, func() (net.Conn, error) { return net.Dial("unix", netutil.NativeProxySocket) })
	addr := "http://" + l.Addr().String()
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = netutil.ProxyEnv(os.Environ(), addr)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	err = cmd.Run()
	if cmd.ProcessState == nil {
		return 1, err
	}
	status := cmd.ProcessState.Sys().(syscall.WaitStatus)
	if status.Signaled() {
		return 128 + int(status.Signal()), nil
	}
	return status.ExitStatus(), nil
}

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "missing command")
		os.Exit(1)
	}
	code, err := proxyExec(os.Args[1:])
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
	}
	os.Exit(code)
}
