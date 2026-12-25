package console

import (
	"embed"
	"encoding/json"
	"io/fs"
	"net/http"
)

//go:embed web/*
var webFiles embed.FS

// Meta describes the running Basalt Sandbox server mode and endpoints for the Web Console.
type Meta struct {
	Mode         string   `json:"mode"`
	Version      string   `json:"version"`
	Driver       string   `json:"driver,omitempty"`
	Socket       string   `json:"socket,omitempty"`
	HTTPAddr     string   `json:"http_addr,omitempty"`
	AuthRequired bool     `json:"auth_required"`
	Capabilities []string `json:"capabilities,omitempty"`
}

// Handler serves the embedded Web Console assets under /console/.
func Handler() http.Handler {
	sub, err := fs.Sub(webFiles, "web")
	if err != nil {
		panic(err)
	}
	return http.StripPrefix("/console/", http.FileServer(http.FS(sub)))
}

// RouteMux is the minimal registration interface satisfied by *http.ServeMux.
type RouteMux interface {
	HandleFunc(string, func(http.ResponseWriter, *http.Request))
}

// Register mounts /v1/meta, /console/, and the root redirect onto mux.
func Register(mux RouteMux, meta Meta, serveUI bool) {
	mux.HandleFunc("GET /v1/meta", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(meta)
	})
	if !serveUI {
		return
	}
	h := Handler()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/console/", http.StatusFound)
	})
	mux.HandleFunc("GET /console", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/console/", http.StatusMovedPermanently)
	})
	mux.HandleFunc("GET /console/{path...}", func(w http.ResponseWriter, r *http.Request) {
		h.ServeHTTP(w, r)
	})
}
