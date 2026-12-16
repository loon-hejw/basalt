package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/hejw/basalt/internal/rpc"
)

// Older clients consume an ordinary JSON response for synchronous tools. Only
// a request supplying a progress token needs an SSE response to its own POST.
func ProgressRequest(w http.ResponseWriter, r *http.Request) (bool, error) {
	if r.Method != http.MethodPost || r.Body == nil {
		return false, nil
	}
	b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, rpc.MaxMessage))
	r.Body.Close()
	if err != nil {
		return false, err
	}
	r.Body = io.NopCloser(bytes.NewReader(b))
	var envelope struct {
		Method string
		Params struct {
			Name string
			Meta struct {
				Token any `json:"progressToken"`
			} `json:"_meta"`
		}
	}
	_ = json.Unmarshal(b, &envelope) // the MCP SDK owns protocol errors
	return envelope.Method == "tools/call" && envelope.Params.Name == "exec" && envelope.Params.Meta.Token != nil, nil
}

type progressChunk struct {
	stream string
	data   []byte
}
type progress struct {
	ctx    context.Context
	chunks chan progressChunk
	done   chan struct{}
}

// Publish the first chunk immediately. Coalesce subsequent writes so lots of
// small writes do not generate a JSON-RPC notification for each byte.
func newProgress(ctx context.Context, notify func(int, string) error) *progress {
	p := &progress{ctx: ctx, chunks: make(chan progressChunk, 8), done: make(chan struct{})}
	go func() {
		defer close(p.done)
		tick := time.NewTicker(100 * time.Millisecond)
		defer tick.Stop()
		pending := map[string]*bytes.Buffer{"stdout": {}, "stderr": {}}
		n := 0
		failed := false
		flush := func() {
			for _, stream := range []string{"stdout", "stderr"} {
				b := pending[stream]
				if b.Len() == 0 {
					continue
				}
				n++
				if !failed && ctx.Err() == nil {
					msg := stream + " " + strings.ToValidUTF8(b.String(), "\uFFFD")
					failed = notify(n, msg) != nil
				}
				b.Reset()
			}
		}
		for {
			select {
			case chunk, ok := <-p.chunks:
				if !ok {
					flush()
					return
				}
				pending[chunk.stream].Write(chunk.data)
				if n == 0 || pending[chunk.stream].Len() >= 4096 {
					flush()
				}
			case <-tick.C:
				flush()
			case <-ctx.Done():
				return
			}
		}
	}()
	return p
}

type progressWriter struct {
	p         *progress
	stream    string
	remaining int
}

func (p *progress) writer(stream string) io.Writer { return &progressWriter{p, stream, rpc.MaxOutput} }
func (w *progressWriter) Write(b []byte) (int, error) {
	n := len(b)
	size := min(n, w.remaining)
	if size > 0 {
		w.remaining -= size
		select {
		case w.p.chunks <- progressChunk{w.stream, bytes.Clone(b[:size])}:
		case <-w.p.ctx.Done():
			return 0, w.p.ctx.Err()
		}
	}
	return n, nil
}
func (p *progress) finish() { close(p.chunks); <-p.done }
