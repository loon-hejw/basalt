// Package policy describes the effective restrictions applied to a sandbox.
package policy

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/netip"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"

	"golang.org/x/net/idna"
)

const GuestCA = "/run/basalt-trust/ca.pem"

type HTTPRule struct {
	Host          string   `json:"host" yaml:"host"`
	Methods       []string `json:"methods,omitempty" yaml:"methods,omitempty"`
	PathPrefixes  []string `json:"path_prefixes,omitempty" yaml:"path_prefixes,omitempty"`
	RedactHeaders []string `json:"redact_headers,omitempty" yaml:"redact_headers,omitempty"`
}

type Policy struct {
	Version            int        `json:"version" yaml:"version"`
	Network            string     `json:"network,omitempty" yaml:"network,omitempty"`
	AllowDomains       []string   `json:"allow_domains" yaml:"allow_domains"`
	HTTPRules          []HTTPRule `json:"http_rules,omitempty" yaml:"http_rules,omitempty"`
	AllowPreviewPorts  []int      `json:"allow_preview_ports,omitempty" yaml:"allow_preview_ports,omitempty"`
	DenyRead           []string   `json:"deny_read,omitempty" yaml:"deny_read,omitempty"`
	CPUs               float64    `json:"cpus,omitempty" yaml:"cpus,omitempty"`
	MemoryMiB          int        `json:"memory_mib,omitempty" yaml:"memory_mib,omitempty"`
	PidsMax            int        `json:"pids_max,omitempty" yaml:"pids_max,omitempty"`
	DiskGiB            int        `json:"disk_gib,omitempty" yaml:"disk_gib,omitempty"`
	TimeoutSeconds     int        `json:"timeout_seconds,omitempty" yaml:"timeout_seconds,omitempty"`
	MaxOutputBytes     int        `json:"max_output_bytes,omitempty" yaml:"max_output_bytes,omitempty"`
	Secrets            []string   `json:"secrets,omitempty" yaml:"secrets,omitempty"`
	EgressProxyProfile string     `json:"egress_proxy_profile,omitempty" yaml:"egress_proxy_profile,omitempty"`
	AllowLandlock      bool       `json:"allow_landlock,omitempty" yaml:"allow_landlock,omitempty"`
}

var (
	envName             = regexp.MustCompile(`^[A-Z_][A-Z0-9_]*$`)
	proxyProfileName    = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
	label               = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	alphabeticTLD       = regexp.MustCompile(`^[a-z]{2,63}$`)
	allowedHTTPMethods  = []string{"GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "OPTIONS"}
	allowedCapabilities = []string{"CAP_KILL", "CAP_NET_ADMIN", "CAP_NET_BIND_SERVICE", "CAP_NET_RAW", "CAP_SETGID", "CAP_SETUID"}
)

func Domain(name string) (string, error) {
	name = strings.ToLower(strings.TrimSuffix(name, "."))
	if len(name) > 253 || !strings.Contains(name, ".") {
		return "", fmt.Errorf("expected exact DNS name, got %q", name)
	}
	if _, err := netip.ParseAddr(name); err == nil {
		return "", errors.New("expected DNS name, got IP address")
	}
	for s := range strings.SplitSeq(name, ".") {
		if !label.MatchString(s) {
			return "", fmt.Errorf("invalid DNS name %q", name)
		}
	}
	tld := name[strings.LastIndexByte(name, '.')+1:]
	if !alphabeticTLD.MatchString(tld) {
		if !strings.HasPrefix(tld, "xn--") {
			return "", fmt.Errorf("invalid DNS suffix %q", tld)
		}
		decoded, err := idna.Lookup.ToUnicode(tld)
		encoded, e := idna.Lookup.ToASCII(decoded)
		if err != nil || e != nil || encoded != tld || decoded == tld {
			return "", fmt.Errorf("invalid IDNA suffix %q", tld)
		}
	}
	return name, nil
}

func (p *Policy) Normalize() error {
	if p == nil {
		return nil
	}
	if p.Version != 1 {
		return errors.New("policy version must be 1")
	}
	if p.Network != "" && p.Network != "none" && p.Network != "egress" {
		return errors.New("policy network must be none or egress")
	}
	if p.CPUs > 32 || p.MemoryMiB > 131072 || p.DiskGiB > 1024 || p.PidsMax > 65536 {
		return errors.New("policy exceeds CPU, memory, disk or process maximum")
	}
	if math.IsNaN(p.CPUs) || math.IsInf(p.CPUs, 0) || p.CPUs < 0 || p.MemoryMiB < 0 || p.DiskGiB < 0 || p.PidsMax < 0 || p.TimeoutSeconds < 0 || p.TimeoutSeconds > 600 || p.MaxOutputBytes < 0 || p.MaxOutputBytes > 65536 {
		return errors.New("invalid policy limit (timeout up to 600 seconds, output up to 65536 bytes per stream)")
	}
	for _, port := range p.AllowPreviewPorts {
		if !ValidPreviewPort(port) {
			return fmt.Errorf("invalid or reserved preview port %d", port)
		}
	}
	slices.Sort(p.AllowPreviewPorts)
	p.AllowPreviewPorts = slices.Compact(p.AllowPreviewPorts)
	for i, h := range p.AllowDomains {
		name, err := Domain(h)
		if err != nil {
			return err
		}
		p.AllowDomains[i] = name
	}
	for _, v := range p.DenyRead {
		if !path.IsAbs(v) || path.Clean(v) != v || strings.ContainsRune(v, 0) {
			return fmt.Errorf("deny_read requires clean absolute paths: %q", v)
		}
	}
	for _, v := range p.Secrets {
		if !envName.MatchString(v) {
			return fmt.Errorf("invalid secret reference %q", v)
		}
	}
	if p.EgressProxyProfile != "" && !proxyProfileName.MatchString(p.EgressProxyProfile) {
		return fmt.Errorf("invalid egress_proxy_profile %q", p.EgressProxyProfile)
	}
	if p.Network == "" && (p.AllowDomains != nil || len(p.Secrets) > 0 || len(p.HTTPRules) > 0 || p.EgressProxyProfile != "") {
		p.Network = "egress"
	}
	if (p.EgressProxyProfile != "" || len(p.Secrets) > 0 || len(p.HTTPRules) > 0) && (p.Network != "egress" || len(p.AllowDomains) == 0) {
		return errors.New("egress_proxy_profile, secret references and http_rules require egress with explicit allow_domains")
	}
	for i := range p.HTTPRules {
		rule := &p.HTTPRules[i]
		host, err := Domain(rule.Host)
		if err != nil {
			return fmt.Errorf("http_rules[%d]: %w", i, err)
		}
		rule.Host = host
		if !slices.Contains(p.AllowDomains, host) {
			return fmt.Errorf("http_rules[%d]: host %q must be in allow_domains", i, host)
		}
		for j, m := range rule.Methods {
			if m = strings.ToUpper(strings.TrimSpace(m)); !slices.Contains(allowedHTTPMethods, m) {
				return fmt.Errorf("http_rules[%d]: unsupported HTTP method %q", i, m)
			}
			rule.Methods[j] = m
		}
		for _, pfx := range rule.PathPrefixes {
			if !strings.HasPrefix(pfx, "/") || strings.ContainsRune(pfx, 0) || strings.Contains(pfx, "..") {
				return fmt.Errorf("http_rules[%d]: invalid path_prefix %q", i, pfx)
			}
		}
		for _, hdr := range rule.RedactHeaders {
			if hdr == "" || strings.ContainsAny(hdr, " \t\r\n:\x00") {
				return fmt.Errorf("http_rules[%d]: invalid redact_header %q", i, hdr)
			}
		}
	}
	for _, v := range []*[]string{&p.AllowDomains, &p.DenyRead, &p.Secrets} {
		slices.Sort(*v)
		*v = slices.Compact(*v)
	}
	return nil
}

func (p *Policy) ValidateMasks(writableRoot bool, workspaceAt string, caches []string) error {
	if p == nil {
		return nil
	}
	roots := append([]string{"/workspace", "/home/sandbox", "/tmp", "/dev/shm"}, caches...)
	if workspaceAt != "" && workspaceAt != "/" {
		roots = append(roots, workspaceAt)
	}
	if writableRoot {
		roots = append(roots, "/")
	}
	for _, name := range p.DenyRead {
		for _, reserved := range []string{"/dev/null", "/proc/self/fd", "/proc/1/fd"} {
			if name == "/" || name == reserved || strings.HasPrefix(reserved, name+"/") {
				return fmt.Errorf("deny_read %q covers a required mount helper path", name)
			}
		}
		mount := ""
		for _, root := range roots {
			if len(root) > len(mount) && (root == "/" || name == root || strings.HasPrefix(name, root+"/")) {
				mount = root
			}
		}
		if mount != "" && name != mount && path.Dir(name) != mount {
			return fmt.Errorf("deny_read %q has a replaceable ancestor under writable mount %q", name, mount)
		}
	}
	return nil
}

func (p *Policy) Clone() *Policy {
	if p == nil {
		return nil
	}
	out := *p
	out.AllowDomains, out.AllowPreviewPorts = slices.Clone(p.AllowDomains), slices.Clone(p.AllowPreviewPorts)
	out.Secrets, out.DenyRead = slices.Clone(p.Secrets), slices.Clone(p.DenyRead)
	if len(p.HTTPRules) > 0 {
		out.HTTPRules = make([]HTTPRule, len(p.HTTPRules))
		for i, r := range p.HTTPRules {
			r.Methods, r.PathPrefixes, r.RedactHeaders = slices.Clone(r.Methods), slices.Clone(r.PathPrefixes), slices.Clone(r.RedactHeaders)
			out.HTTPRules[i] = r
		}
	}
	return &out
}

func (p *Policy) Digest() string {
	if p == nil {
		return ""
	}
	b, _ := json.Marshal(p)
	return fmt.Sprintf("sha256:%x", sha256.Sum256(b))
}

func (p *Policy) PermitsRead(name string) bool {
	if p == nil {
		return true
	}
	name = path.Clean(name)
	for _, prefix := range p.DenyRead {
		if prefix == "/" || name == prefix || strings.HasPrefix(name, prefix+"/") {
			return false
		}
	}
	return true
}

func ValidPreviewPort(port int) bool { return port > 0 && port <= 65535 && port != 3128 }
func (p *Policy) PermitsPreview(port int) bool {
	return p != nil && ValidPreviewPort(port) && slices.Contains(p.AllowPreviewPorts, port)
}

func (p *Policy) CheckEnv(env []string) error {
	if p == nil {
		return nil
	}
	for _, v := range env {
		if key, _, _ := strings.Cut(v, "="); slices.Contains(p.Secrets, key) {
			return fmt.Errorf("environment variable %s is reserved for a credential reference", key)
		}
	}
	return nil
}

func (p *Policy) Timeout(request int) int {
	if p == nil || p.TimeoutSeconds == 0 {
		return request
	}
	if request == 0 {
		return p.TimeoutSeconds
	}
	return min(request, p.TimeoutSeconds)
}

func (p *Policy) OutputLimit() int {
	if p == nil {
		return 0
	}
	return p.MaxOutputBytes
}

func capValue[T int | float64](a, b T) T {
	if a == 0 {
		return b
	}
	if b == 0 {
		return a
	}
	return min(a, b)
}

func Restrict(request, ceiling *Policy) (*Policy, error) {
	request = request.Clone()
	if ceiling == nil {
		return request, request.Normalize()
	}
	ceiling = ceiling.Clone()
	if err := ceiling.Normalize(); err != nil {
		return nil, err
	}
	if request == nil {
		cp := *ceiling
		cp.Secrets, cp.AllowPreviewPorts, cp.AllowLandlock = nil, nil, false
		return &cp, cp.Normalize()
	}
	p := *request
	if err := p.Normalize(); err != nil {
		return nil, err
	}
	p.CPUs, p.MemoryMiB, p.PidsMax = capValue(p.CPUs, ceiling.CPUs), capValue(p.MemoryMiB, ceiling.MemoryMiB), capValue(p.PidsMax, ceiling.PidsMax)
	p.DiskGiB, p.TimeoutSeconds, p.MaxOutputBytes = capValue(p.DiskGiB, ceiling.DiskGiB), capValue(p.TimeoutSeconds, ceiling.TimeoutSeconds), capValue(p.MaxOutputBytes, ceiling.MaxOutputBytes)
	p.AllowPreviewPorts = slices.DeleteFunc(p.AllowPreviewPorts, func(port int) bool { return !ceiling.PermitsPreview(port) })
	p.DenyRead = append(slices.Clone(p.DenyRead), ceiling.DenyRead...)
	p.AllowLandlock = p.AllowLandlock && ceiling.AllowLandlock
	if ceiling.Network == "none" || p.Network == "" {
		p.Network = ceiling.Network
	}
	if ceiling.AllowDomains != nil {
		if p.AllowDomains == nil {
			p.AllowDomains = slices.Clone(ceiling.AllowDomains)
		} else {
			p.AllowDomains = slices.DeleteFunc(slices.Clone(p.AllowDomains), func(v string) bool { return !slices.Contains(ceiling.AllowDomains, v) })
		}
	}
	for _, s := range p.Secrets {
		if !slices.Contains(ceiling.Secrets, s) {
			return nil, fmt.Errorf("credential %q is outside operator policy", s)
		}
	}
	if ceiling.EgressProxyProfile != "" {
		if p.EgressProxyProfile == "" {
			p.EgressProxyProfile = ceiling.EgressProxyProfile
		} else if p.EgressProxyProfile != ceiling.EgressProxyProfile {
			return nil, fmt.Errorf("egress_proxy_profile %q is outside operator policy", p.EgressProxyProfile)
		}
	}
	return &p, p.Normalize()
}

func NormalizeCapabilities(raw []string) ([]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var out []string
	for _, entry := range raw {
		if strings.TrimSpace(entry) == "" {
			return nil, errors.New("invalid empty Linux capability")
		}
		for part := range strings.SplitSeq(entry, ",") {
			token := strings.ToUpper(strings.TrimSpace(part))
			if token == "" {
				return nil, errors.New("invalid empty Linux capability")
			}
			if !strings.HasPrefix(token, "CAP_") {
				token = "CAP_" + token
			}
			if !slices.Contains(allowedCapabilities, token) {
				return nil, fmt.Errorf("unsupported Linux capability %q (allowed: %s)", token, strings.Join(allowedCapabilities, ", "))
			}
			out = append(out, token)
		}
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

func WriteTrustBundle(dest string, certificate []byte) error {
	data, err := TrustBundle(certificate)
	if err != nil {
		return err
	}
	return os.WriteFile(dest, data, 0444)
}

func TrustBundle(certificate []byte) ([]byte, error) {
	for _, name := range []string{"/etc/ssl/certs/ca-certificates.crt", "/etc/ssl/cert.pem", "/etc/pki/tls/certs/ca-bundle.crt"} {
		if system, err := os.ReadFile(name); err == nil && len(system) > 0 {
			return append(append(bytes.TrimSpace(system), '\n'), certificate...), nil
		}
	}
	return nil, fmt.Errorf("cannot locate the system CA bundle")
}

func (p *Policy) TrustEnv(env []string, caFile string) []string {
	if p == nil || len(p.Secrets) == 0 {
		return env
	}
	for _, key := range []string{"SSL_CERT_FILE", "CURL_CA_BUNDLE", "GIT_SSL_CAINFO", "REQUESTS_CA_BUNDLE", "PIP_CERT", "NODE_EXTRA_CA_CERTS", "npm_config_cafile"} {
		env = append(env, key+"="+caFile)
	}
	for _, name := range p.Secrets {
		env = append(env, name+"=BASALT_SECRET_"+name)
	}
	return env
}
