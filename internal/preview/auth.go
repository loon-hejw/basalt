package preview

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hejw/basalt/internal/core/id"
	"github.com/hejw/basalt/internal/policy"
	"golang.org/x/time/rate"
)

type Config struct {
	ControlOrigin  string `json:"control_origin"`
	Domain         string `json:"domain"`
	SigningKeyFile string `json:"signing_key_file"`
}

// Claims is signed for a particular purpose and bound to the task's ready timestamp.
type Claims struct {
	Kind, Tenant, Owner, ID string
	Port                    int
	Ready, Expires          int64
	Challenge               string `json:",omitempty"`
}

type bucket struct {
	limiter *rate.Limiter
	last    time.Time
}

type Gateway struct {
	Control      *url.URL
	domain, port string
	key          []byte
	mu           sync.Mutex
	buckets      map[string]bucket
	swept        time.Time
}

func Open(c Config) (*Gateway, error) {
	control, err := url.Parse(c.ControlOrigin)
	if err != nil || control.Scheme != "https" || control.Hostname() == "" || control.User != nil || control.RawQuery != "" || control.Fragment != "" || control.Path != "" {
		return nil, errors.New("preview control_origin must be an HTTPS origin")
	}
	d, err := url.Parse("https://" + c.Domain)
	if err != nil || d.User != nil || d.Path != "" || d.Fragment != "" || d.RawQuery != "" || d.Host == "" {
		return nil, errors.New("invalid preview domain")
	}
	domain, err := policy.Domain(d.Hostname())
	if err != nil || strings.EqualFold(control.Hostname(), domain) || strings.HasSuffix(strings.ToLower(control.Hostname()), "."+domain) {
		return nil, errors.New("preview domain must be separate from the controller")
	}
	if d.Port() != "" {
		if port, err := strconv.Atoi(d.Port()); err != nil || port < 1 || port > 65535 {
			return nil, errors.New("invalid preview HTTPS port")
		}
	}
	f, err := os.Open(c.SigningKeyFile)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() < 32 || info.Size() > 4096 {
		return nil, errors.New("preview signing key must be a private regular file of 32..4096 bytes")
	}
	key, err := io.ReadAll(io.LimitReader(f, 4097))
	if err != nil || len(key) < 32 || len(key) > 4096 {
		return nil, errors.New("invalid preview signing key")
	}
	return &Gateway{Control: control, domain: domain, port: d.Port(), key: key, buckets: map[string]bucket{}}, nil
}

func (g *Gateway) Host(key string, port int) string {
	host := strconv.Itoa(port) + "-" + key + "." + g.domain
	if g.port != "" {
		return net.JoinHostPort(host, g.port)
	}
	return host
}

// Target returns inZone even for malformed preview hosts so they cannot reach control routes.
func (g *Gateway) Target(host string) (key string, port int, inZone bool) {
	name := strings.TrimSuffix((&url.URL{Host: strings.ToLower(host)}).Hostname(), ".")
	if name != g.domain && !strings.HasSuffix(name, "."+g.domain) {
		return "", 0, false
	}
	raw, key, ok := strings.Cut(strings.TrimSuffix(name, "."+g.domain), "-")
	port, err := strconv.Atoi(raw)
	if !ok || err != nil || !policy.ValidPreviewPort(port) || !id.Valid(key) || !strings.EqualFold(g.Host(key, port), host) {
		return "", 0, true
	}
	return key, port, true
}

func (g *Gateway) macSum(data []byte) []byte {
	m := hmac.New(sha256.New, g.key)
	m.Write(data)
	return m.Sum(nil)
}

func (g *Gateway) Sign(c Claims) string {
	data, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(data) + "." + base64.RawURLEncoding.EncodeToString(g.macSum(data))
}

func (g *Gateway) Check(token, kind, key string, port int) (Claims, bool) {
	var c Claims
	body, sig, ok := strings.Cut(token, ".")
	if !ok || len(token) > 8192 {
		return c, false
	}
	data, err := base64.RawURLEncoding.DecodeString(body)
	if err != nil {
		return c, false
	}
	digest, err := base64.RawURLEncoding.DecodeString(sig)
	if err != nil || !hmac.Equal(digest, g.macSum(data)) || json.Unmarshal(data, &c) != nil {
		return c, false
	}
	return c, c.Kind == kind && c.ID == key && c.Port == port && c.Expires > time.Now().Unix()
}

func Nonce() string {
	var b [32]byte
	rand.Read(b[:])
	return base64.RawURLEncoding.EncodeToString(b[:])
}

func Challenge(nonce string) string {
	sum := sha256.Sum256([]byte(nonce))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func Cookie(w http.ResponseWriter, name, value string, age int) {
	http.SetCookie(w, &http.Cookie{Name: CookiePrefix + name, Value: value, MaxAge: age, Path: "/", Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode})
}

// Allow limits authenticated traffic per identity. Idle buckets expire after a minute.
func (g *Gateway) Allow(tenant, owner string) bool {
	key := tenant + "/" + owner
	g.mu.Lock()
	defer g.mu.Unlock()
	now := time.Now()
	if now.Sub(g.swept) >= time.Minute {
		for k, b := range g.buckets {
			if now.Sub(b.last) >= time.Minute {
				delete(g.buckets, k)
			}
		}
		g.swept = now
	}
	b := g.buckets[key]
	if b.limiter == nil {
		b.limiter = rate.NewLimiter(60, 120)
	}
	b.last = now
	g.buckets[key] = b
	return b.limiter.Allow()
}
