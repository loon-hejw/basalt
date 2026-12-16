package cluster

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"
)

func peer(r *http.Request, name string) bool {
	return name != "" && r.TLS != nil && len(r.TLS.VerifiedChains) > 0 && r.TLS.VerifiedChains[0][0].VerifyHostname(name) == nil
}

// An integrating gateway can attest principals over mTLS. Public callers can
// also use scoped bearer credentials; forwarded identity headers alone have no authority.
func (c ServerConfig) authenticate(r *http.Request) (Principal, bool) {
	for _, name := range c.IdentityProxies {
		if peer(r, name) {
			p := Principal{Tenant: r.Header.Get("X-Basalt-Tenant"), Owner: r.Header.Get("X-Basalt-Owner"), Permissions: strings.Fields(r.Header.Get("X-Basalt-Permissions"))}
			return p, p.valid()
		}
	}
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || token == "" {
		return Principal{}, false
	}
	digest := sha256.Sum256([]byte(token))
	p, ok := c.Credentials[hex.EncodeToString(digest[:])]
	return p, ok
}
