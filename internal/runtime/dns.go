package runtime

import (
	"bufio"
	"net"
	"os"
	"strings"

	"github.com/hejw/basalt/internal/core/safefs"
)

func effectiveNameservers() []string {
	ns := parseNameservers("/etc/resolv.conf")
	if len(ns) > 0 && allLoopback(ns) {
		if up := parseNameservers("/run/systemd/resolve/resolv.conf"); len(up) > 0 {
			return up
		}
	}
	return ns
}

func parseNameservers(path string) []string {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []string
	for sc := bufio.NewScanner(f); sc.Scan(); {
		if fields := strings.Fields(sc.Text()); len(fields) >= 2 && fields[0] == "nameserver" {
			out = append(out, fields[1])
		}
	}
	return out
}

func allLoopback(addrs []string) bool {
	for _, a := range addrs {
		if ip := net.ParseIP(a); ip == nil || !ip.IsLoopback() {
			return false
		}
	}
	return len(addrs) > 0
}

func writeResolvConf(merged string) error {
	ns := effectiveNameservers()
	if len(ns) == 0 {
		return nil
	}
	var b strings.Builder
	for _, s := range ns {
		b.WriteString("nameserver " + s + "\n")
	}
	return writeImageConfig(merged, "etc/resolv.conf", b.String())
}

func writeHostResolvConf(merged string) error {
	if data, err := os.ReadFile("/etc/resolv.conf"); err == nil && len(strings.TrimSpace(string(data))) > 0 {
		return writeImageConfig(merged, "etc/resolv.conf", string(data))
	}
	return writeResolvConf(merged)
}

func writeHosts(merged, ip, hostname string) error {
	contents := "127.0.0.1\tlocalhost\n"
	if ip != "" && hostname != "" {
		contents += ip + "\t" + hostname + "\n"
	}
	return writeImageConfig(merged, "etc/hosts", contents)
}

func writeImageConfig(merged, path, contents string) error {
	root, err := os.OpenRoot(merged)
	if err != nil {
		return err
	}
	defer root.Close()
	return safefs.WriteConfig(root, path, []byte(contents))
}
