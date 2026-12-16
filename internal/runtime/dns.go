package runtime

import (
	"bufio"
	"net"
	"os"
	"strings"

	"github.com/hejw/likedocker/internal/core/safefs"
)

// effectiveNameservers returns the host's reachable upstream DNS servers for the
// container. A systemd-resolved stub (127.0.0.53) is unreachable from the
// container's network namespace, so if every nameserver in /etc/resolv.conf is
// loopback, fall back to the real upstreams in /run/systemd/resolve/resolv.conf.
func effectiveNameservers() []string {
	ns := parseNameservers("/etc/resolv.conf")
	if len(ns) > 0 && allLoopback(ns) {
		if up := parseNameservers("/run/systemd/resolve/resolv.conf"); len(up) > 0 {
			return up
		}
	}
	return ns
}

// parseNameservers extracts "nameserver <ip>" entries from a resolv.conf file.
func parseNameservers(path string) []string {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) >= 2 && fields[0] == "nameserver" {
			out = append(out, fields[1])
		}
	}
	return out
}

// allLoopback reports whether every address parses to a loopback IP.
func allLoopback(addrs []string) bool {
	for _, a := range addrs {
		ip := net.ParseIP(a)
		if ip == nil || !ip.IsLoopback() {
			return false
		}
	}
	return len(addrs) > 0
}

// writeResolvConf writes the effective nameservers into <merged>/etc/resolv.conf.
// If no usable upstream is found it writes nothing (the corporate/internal DNS
// must come from the host; we deliberately do not hardcode a public resolver).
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

// writeHostResolvConf copies the host's /etc/resolv.conf verbatim for
// --network host containers, where loopback stubs (e.g. 127.0.0.53) remain
// reachable. Falls back to writeResolvConf if unavailable.
func writeHostResolvConf(merged string) error {
	data, err := os.ReadFile("/etc/resolv.conf")
	if err != nil || len(strings.TrimSpace(string(data))) == 0 {
		return writeResolvConf(merged)
	}
	return writeImageConfig(merged, "etc/resolv.conf", string(data))
}

// writeHosts writes a minimal /etc/hosts into <merged>/etc, mapping localhost
// and the container's own hostname to its IP.
func writeHosts(merged, ip, hostname string) error {
	var b strings.Builder
	b.WriteString("127.0.0.1\tlocalhost\n")
	if ip != "" && hostname != "" {
		b.WriteString(ip + "\t" + hostname + "\n")
	}
	return writeImageConfig(merged, "etc/hosts", b.String())
}

func writeImageConfig(merged, path, contents string) error {
	root, err := os.OpenRoot(merged)
	if err != nil {
		return err
	}
	defer root.Close()
	return safefs.WriteConfig(root, path, []byte(contents))
}
