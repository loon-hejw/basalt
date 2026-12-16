package policy

import (
	"bytes"
	"fmt"
	"os"
)

const GuestCA = "/run/basalt-trust/ca.pem"

// WriteTrustBundle preserves public registry trust for clients that replace their CA file.
func WriteTrustBundle(dest string, certificate []byte) error {
	data, err := TrustBundle(certificate)
	if err != nil {
		return err
	}
	return os.WriteFile(dest, data, 0444)
}

// TrustBundle includes the public roots when installing a per-service issuer.
func TrustBundle(certificate []byte) ([]byte, error) {
	var system []byte
	for _, name := range []string{"/etc/ssl/certs/ca-certificates.crt", "/etc/ssl/cert.pem", "/etc/pki/tls/certs/ca-bundle.crt"} {
		data, err := os.ReadFile(name)
		if err == nil {
			system = data
			break
		}
	}
	if len(system) == 0 {
		return nil, fmt.Errorf("cannot locate the system CA bundle")
	}
	data := append(bytes.TrimSpace(system), '\n')
	data = append(data, certificate...)
	return data, nil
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
