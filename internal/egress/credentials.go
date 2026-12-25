package egress

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/hejw/basalt/internal/core/safefs"
	"github.com/hejw/basalt/internal/policy"
)

// Credential records are operator configuration. A workload can name a reference but cannot select its backing file.
type Credential struct {
	Name   string `json:"name"`
	Tenant string `json:"tenant"`
	Owner  string `json:"owner"`
	Host   string `json:"host"`
	Header string `json:"header"`
	Scheme string `json:"scheme"`
	File   string `json:"file"`
}
type binding struct {
	Credential
	value string
}
type broker struct {
	hosts  map[string][]binding
	leaves map[string]*tls.Certificate
}

func privateFile(name string, max int64) ([]byte, error) {
	if !filepath.IsAbs(name) {
		return nil, errors.New("credential catalog paths must be absolute")
	}
	f, err := os.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	uid := st.Sys().(*syscall.Stat_t).Uid
	if (uid != 0 && uid != uint32(os.Geteuid())) || !st.Mode().IsRegular() || st.Mode().Perm()&0077 != 0 || st.Size() > max {
		return nil, errors.New("credential catalog and secret files must be private regular files within the size limit")
	}
	return safefs.ReadLimited(f, max)
}
func resolve(env string, p *policy.Policy, tenant, owner string) (map[string][]binding, error) {
	raw, err := privateFile(env, 1<<20)
	if err != nil {
		return nil, fmt.Errorf("open host credential catalog: %w", err)
	}
	var entries []Credential
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&entries); err != nil {
		return nil, errors.New("invalid host credential catalog")
	}
	hosts := map[string][]binding{}
	for _, ref := range p.Secrets {
		matched := false
		for _, e := range entries {
			if e.Name != ref || e.Tenant != tenant || e.Owner != owner {
				continue
			}
			host, err := policy.Domain(e.Host)
			if err != nil {
				return nil, err
			}
			if !slices.Contains(p.AllowDomains, host) {
				continue
			}
			if err := normalizeCredential(&e); err != nil {
				return nil, err
			}
			v, err := privateFile(e.File, 64<<10)
			if err != nil {
				return nil, fmt.Errorf("read authorized credential %s: %w", ref, err)
			}
			value := strings.TrimSuffix(strings.TrimSuffix(string(v), "\n"), "\r")
			if value == "" || strings.IndexFunc(value, func(r rune) bool { return r < 32 || r == 127 }) >= 0 {
				return nil, fmt.Errorf("invalid value for credential %s", ref)
			}
			hosts[host] = append(hosts[host], binding{e, value})
			matched = true
		}
		if !matched {
			return nil, fmt.Errorf("credential %s has no authorized binding for this identity and allow_domains", ref)
		}
	}
	return hosts, nil
}
func normalizeCredential(e *Credential) error {
	if e.Header == "" {
		e.Header = "Authorization"
	}
	if !validHeader(e.Header) {
		return errors.New("credential header must be Authorization or a custom X- header")
	}
	e.Header = http.CanonicalHeaderKey(e.Header)
	switch e.Scheme {
	case "":
		e.Scheme = "bearer"
	case "bearer", "basic", "raw":
	default:
		return errors.New("invalid credential scheme")
	}
	return nil
}

func validHeader(s string) bool {
	if strings.EqualFold(s, "Authorization") {
		return true
	}
	if !strings.HasPrefix(strings.ToLower(s), "x-") {
		return false
	}
	for _, r := range s {
		if r != '-' && !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9') {
			return false
		}
	}
	return len(s) > 2
}
func (p *Policy) Configure(spec *policy.Policy, tenant, owner string) ([]byte, error) {
	if spec == nil {
		return nil, nil
	}
	p.Allowed = slices.Clone(spec.AllowDomains)
	p.HTTPRules = slices.Clone(spec.HTTPRules)
	if len(spec.Secrets) == 0 && len(spec.HTTPRules) == 0 {
		return nil, nil
	}
	if tenant == "" && owner == "" {
		tenant = "local"
		owner = fmt.Sprintf("uid-%d", os.Getuid())
	}
	entries := map[string][]binding{}
	if len(spec.Secrets) > 0 {
		if p.Provider != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			vals, err := p.Provider.Resolve(ctx, spec, tenant, owner)
			cancel()
			if err != nil {
				return nil, err
			}
			for _, v := range vals {
				host, err := policy.Domain(v.Host)
				cred := Credential{Name: v.Name, Tenant: tenant, Owner: owner, Host: host, Header: v.Header, Scheme: v.Scheme}
				if err != nil || !slices.Contains(spec.AllowDomains, host) || normalizeCredential(&cred) != nil {
					return nil, fmt.Errorf("invalid dynamic credential for %q", v.Name)
				}
				entries[host] = append(entries[host], binding{Credential: cred, value: v.Value})
			}
		} else {
			var err error
			entries, err = resolve(os.Getenv("BASALT_CREDENTIALS"), spec, tenant, owner)
			if err != nil {
				return nil, err
			}
		}
	}
	interceptHosts := map[string]bool{}
	for domain := range entries {
		interceptHosts[domain] = true
	}
	for _, rule := range spec.HTTPRules {
		interceptHosts[rule.Host] = true
	}
	b := &broker{hosts: entries, leaves: map[string]*tls.Certificate{}}
	now := time.Now()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	ca := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "basalt sandbox egress"}, NotBefore: now.Add(-time.Minute), NotAfter: now.AddDate(1, 0, 0), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	for domain := range interceptHosts {
		ca.PermittedDNSDomains = append(ca.PermittedDNSDomains, domain)
	}
	slices.Sort(ca.PermittedDNSDomains)
	ca.PermittedDNSDomainsCritical = true
	root, err := x509.CreateCertificate(rand.Reader, ca, ca, &caKey.PublicKey, caKey)
	if err != nil {
		return nil, err
	}
	serial := int64(2)
	for host := range interceptHosts {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return nil, err
		}
		leaf := &x509.Certificate{SerialNumber: big.NewInt(serial), DNSNames: []string{host}, NotBefore: ca.NotBefore, NotAfter: ca.NotAfter, KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
		cert, err := x509.CreateCertificate(rand.Reader, leaf, ca, &key.PublicKey, caKey)
		if err != nil {
			return nil, err
		}
		b.leaves[host] = &tls.Certificate{Certificate: [][]byte{cert}, PrivateKey: key}
		serial++
	}
	p.broker = b
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: root}), nil
}

func (b binding) apply(h http.Header) {
	vals := h.Values(b.Header)
	if len(vals) != 1 {
		return
	}
	v := vals[0]
	marker := "BASALT_SECRET_" + b.Name
	switch b.Scheme {
	case "bearer":
		scheme, token, ok := strings.Cut(v, " ")
		if ok && strings.EqualFold(scheme, "Bearer") && token == marker {
			h.Set(b.Header, "Bearer "+b.value)
		}
	case "basic":
		scheme, encoded, ok := strings.Cut(v, " ")
		if !ok || !strings.EqualFold(scheme, "Basic") {
			return
		}
		decoded, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			return
		}
		user, password, ok := strings.Cut(string(decoded), ":")
		if ok && user == marker && password == "" {
			h.Set(b.Header, "Basic "+base64.StdEncoding.EncodeToString([]byte(b.value+":")))
			return
		}
		if ok && password == marker {
			h.Set(b.Header, "Basic "+base64.StdEncoding.EncodeToString([]byte(user+":"+b.value)))
		}
	case "raw":
		if v == marker {
			h.Set(b.Header, b.value)
		}
	}
}

// CheckCredentials validates the final claim owner before a prewarmed session becomes visible.
func CheckCredentials(p *policy.Policy, tenant, owner string) error {
	if p == nil || len(p.Secrets) == 0 {
		return nil
	}
	if tenant == "" && owner == "" {
		tenant = "local"
		owner = fmt.Sprintf("uid-%d", os.Getuid())
	}
	_, err := resolve(os.Getenv("BASALT_CREDENTIALS"), p, tenant, owner)
	return err
}
