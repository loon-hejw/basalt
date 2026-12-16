package main

import (
	"context"
	"net"
	"net/http"
	"net/url"
	"strconv"

	"github.com/hejw/basalt/internal/preview"
)

// Only hostOnly vsock connections reach this handler.
func guestPreview(next http.Handler, gate *guestGate) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("HEAD /preview", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(preview.ProbeHeader, "1")
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/preview/{port}", func(w http.ResponseWriter, r *http.Request) {
		port, err := strconv.Atoi(r.PathValue("port"))
		gate.RLock()
		allowed := !gate.closing && err == nil && activePolicy.Load().PermitsPreview(port)
		gate.RUnlock()
		if !allowed {
			http.Error(w, "preview port denied", http.StatusForbidden)
			return
		}
		host := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
		transport := preview.Transport(func(ctx context.Context) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp4", host)
		})
		preview.Forward(w, r, transport, url.URL{Scheme: "http", Host: host}, r.Header.Get(preview.PathHeader), "", "", true)
	})
	mux.Handle("/", next)
	return mux
}
