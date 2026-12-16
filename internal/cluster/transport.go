package cluster

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/hejw/basalt/internal/tracecontext"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/hejw/basalt/internal/core/safefs"
	"github.com/hejw/basalt/internal/rpc"
)

func decode(r io.Reader, v any) error {
	d := json.NewDecoder(r)
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return err
	}
	if err := d.Decode(new(any)); err != io.EOF {
		return errors.New("expected one JSON value")
	}
	return nil
}

func (f TLSFiles) config() (*tls.Config, error) {
	cert, err := tls.LoadX509KeyPair(f.Cert, f.Key)
	if err != nil {
		return nil, err
	}
	pem, err := os.ReadFile(f.CA)
	if err != nil {
		return nil, err
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pem) {
		return nil, errors.New("invalid cluster CA")
	}
	return &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{cert}, RootCAs: roots, ClientCAs: roots}, nil
}

func client(cfg *tls.Config, name string) *http.Client {
	c := cfg.Clone()
	c.ServerName = name
	return &http.Client{
		Transport:     tracecontext.Transport{Name: "worker.rpc", Base: &http.Transport{TLSClientConfig: c, ForceAttemptHTTP2: true, DialContext: (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext, TLSHandshakeTimeout: 5 * time.Second, IdleConnTimeout: 90 * time.Second}},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func post(ctx context.Context, c *http.Client, address string, in, out any) error {
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, address, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	cmd, isCommand := in.(command)
	if isCommand && cmd.Tool.Streaming() {
		req.Header.Set("Accept", rpc.ExecStreamType)
	}
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("node protocol HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	if out == nil {
		return nil
	}
	if isCommand && resp.Header.Get("Content-Type") == rpc.ExecStreamType {
		return rpc.ReadExecStream(resp.Body, cmd.Tool.Stdout, cmd.Tool.Stderr, out)
	}
	b, err := safefs.ReadLimited(resp.Body, rpc.MaxMessage)
	if err != nil {
		return err
	}
	return decode(bytes.NewReader(b), out)
}

func jsonReply(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func serve(ctx context.Context, addr string, cfg *tls.Config, h http.Handler) error {
	srv := &http.Server{Addr: addr, TLSConfig: cfg, Handler: tracecontext.Handler("cluster.http", h), ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 60 * time.Second, IdleTimeout: 90 * time.Second}
	srv.BaseContext = func(net.Listener) context.Context { return ctx }
	done := make(chan error, 1)
	go func() { done <- srv.ListenAndServeTLS("", "") }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		stop, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := srv.Shutdown(stop); err != nil {
			_ = srv.Close()
		}
		err := <-done
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return ctx.Err()
	}
}
