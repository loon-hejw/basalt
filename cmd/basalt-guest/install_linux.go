package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/hejw/basalt/internal/policy"
	"github.com/hejw/basalt/internal/rpc"
	"golang.org/x/sys/unix"
)

func installPackages(req rpc.StageCommand) error {
	if err := rpc.ValidatePackages(req.Args); err != nil {
		return err
	}
	var path string
	var args []string
	for _, m := range [][]string{
		{"/usr/bin/apt-get", "-o", "Dpkg::Use-Pty=0", "-y", "--no-remove", "install", "--"},
		{"/sbin/apk", "add", "--"},
		{"/usr/bin/dnf", "-y", "install", "--"},
		{"/usr/bin/yum", "-y", "install", "--"},
	} {
		if st, err := os.Stat(m[0]); err == nil && st.Mode().IsRegular() && st.Mode().Perm()&0111 != 0 {
			path = m[0]
			args = append(append([]string{}, m...), req.Args...)
			break
		}
	}
	if path == "" {
		return errors.New("no supported package manager in OCI image")
	}
	allowed := uint32(1<<unix.CAP_CHOWN | 1<<unix.CAP_DAC_OVERRIDE | 1<<unix.CAP_FOWNER | 1<<unix.CAP_FSETID | 1<<unix.CAP_SETGID | 1<<unix.CAP_SETUID)
	for cap := uintptr(0); ; cap++ {
		if _, err := unix.PrctlRetInt(unix.PR_CAPBSET_READ, cap, 0, 0, 0); errors.Is(err, unix.EINVAL) {
			break
		} else if err != nil {
			return err
		}
		if cap >= 32 || allowed&(1<<cap) == 0 {
			if err := unix.Prctl(unix.PR_CAPBSET_DROP, cap, 0, 0, 0); err != nil {
				return err
			}
		}
	}
	h := unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}
	d := [2]unix.CapUserData{{Effective: allowed, Permitted: allowed}, {}}
	if err := unix.Capset(&h, &d[0]); err != nil {
		return err
	}
	runtime.KeepAlive(&d)
	if err := policy.RestrictSyscalls(); err != nil {
		return err
	}
	env := []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "HOME=/root", "DEBIAN_FRONTEND=noninteractive", "LANG=C"}
	ca := ""
	for _, v := range req.Env {
		k, value, _ := strings.Cut(v, "=")
		switch k {
		case "SSL_CERT_FILE", "NODE_EXTRA_CA_CERTS", "PIP_CERT", "CURL_CA_BUNDLE", "REQUESTS_CA_BUNDLE", "GIT_SSL_CAINFO", "npm_config_cafile":
			if value == policy.GuestCA {
				env, ca = append(env, v), value
			}
		case "HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy":
			if value == "http://127.0.0.1:3128" {
				env = append(env, v)
			}
		}
	}
	var trustArgs []string
	if ca != "" {
		switch path {
		case "/usr/bin/apt-get":
			trustArgs = []string{"-o", "Acquire::https::CaInfo=" + ca}
		case "/usr/bin/dnf", "/usr/bin/yum":
			trustArgs = []string{"--setopt=sslcacert=" + ca}
		}
		args = append([]string{path}, append(trustArgs, args[1:]...)...)
	}
	if path == "/usr/bin/apt-get" {
		lists, err := filepath.Glob("/var/lib/apt/lists/*_Packages*")
		if err != nil {
			return err
		}
		if len(lists) == 0 {
			update := exec.Command(path, append(trustArgs, "-o", "APT::Update::Error-Mode=any", "update")...)
			update.Env, update.Stdout, update.Stderr = env, os.Stdout, os.Stderr
			if err = update.Run(); err != nil {
				return err
			}
		}
	}
	return unix.Exec(path, args, env)
}
