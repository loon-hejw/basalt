package cluster

import (
	"context"
	"net"
	"net/http"
	"net/url"
	"strconv"

	"github.com/hejw/basalt/internal/core/id"
	"github.com/hejw/basalt/internal/core/taskstate"
	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/policy"
	"github.com/hejw/basalt/internal/preview"
	"github.com/hejw/basalt/internal/rpc"
	"github.com/hejw/basalt/internal/tracecontext"
)

type previewBackend interface {
	servePreview(http.ResponseWriter, *http.Request, string, int)
}

func registerWorkerPreview(mux *http.ServeMux, backends map[string]nodeBackend) {
	mux.HandleFunc("/internal/preview/{driver}/{id}/{port}", func(w http.ResponseWriter, r *http.Request) {
		key := r.PathValue("id")
		port, err := strconv.Atoi(r.PathValue("port"))
		b, ok := backends[r.PathValue("driver")].(previewBackend)
		if err != nil || !ok || !id.Valid(key) || !policy.ValidPreviewPort(port) {
			http.Error(w, "invalid preview target", http.StatusForbidden)
			return
		}
		b.servePreview(w, r, key, port)
	})
}

func allowsLocalPreview(spec *driver.Spec, r *http.Request, port int) bool {
	return spec != nil && spec.Mode == driver.ModeSession && spec.Tenant != "" && spec.Owner != "" &&
		spec.Tenant == r.Header.Get(preview.TenantHeader) && spec.Owner == r.Header.Get(preview.OwnerHeader) && spec.Policy.PermitsPreview(port)
}

func (w sessionWorker) servePreview(out http.ResponseWriter, r *http.Request, key string, port int) {
	t, err := w.b.Manager.Running(key)
	if err != nil || t.State != taskstate.Running || t.Workload == nil || !allowsLocalPreview(&t.Workload.Spec, r, port) {
		http.Error(out, "preview target denied", http.StatusForbidden)
		return
	}
	if r.Method == http.MethodHead && r.Header.Get(preview.ProbeHeader) == "1" {
		capability, err := w.b.Call(r.Context(), key, rpc.Request{Op: rpc.OpProcessCapabilities})
		if err != nil || capability.Stdout != rpc.ProcessCapability {
			http.Error(out, "this container session does not support preview", http.StatusConflict)
			return
		}
		out.Header().Set(preview.ProbeHeader, "1")
		out.WriteHeader(http.StatusNoContent)
		return
	}
	transport := tracecontext.Transport{
		Base: preview.Transport(func(ctx context.Context) (net.Conn, error) { return w.b.Manager.DialProcessPort(ctx, key, port) }),
		Name: "basalt.preview.container",
	}
	preview.Forward(out, r, transport, url.URL{Scheme: "http", Host: net.JoinHostPort("127.0.0.1", strconv.Itoa(port))}, r.Header.Get(preview.PathHeader), "", "", true)
}

func forwardGuestPreview(out http.ResponseWriter, r *http.Request, port int, transport http.RoundTripper) {
	traced := tracecontext.Transport{Base: transport, Name: "basalt.preview.guest"}
	probe, _ := http.NewRequestWithContext(r.Context(), http.MethodHead, "http://guest/preview", nil)
	resp, err := traced.RoundTrip(probe)
	if err != nil {
		http.Error(out, "guest unavailable", http.StatusBadGateway)
		return
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent || resp.Header.Get(preview.ProbeHeader) != "1" {
		http.Error(out, "this guest does not support preview", http.StatusConflict)
		return
	}
	if r.Method == http.MethodHead && r.Header.Get(preview.ProbeHeader) == "1" {
		out.Header().Set(preview.ProbeHeader, "1")
		out.WriteHeader(http.StatusNoContent)
		return
	}
	dst := url.URL{Scheme: "http", Host: "guest", Path: "/preview/" + strconv.Itoa(port)}
	preview.Forward(out, r, traced, dst, r.Header.Get(preview.PathHeader), r.Header.Get(preview.TenantHeader), r.Header.Get(preview.OwnerHeader), false)
}
