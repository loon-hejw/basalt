package tools

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/hejw/basalt/internal/rpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// ProgressRequest reports whether r is an exec tool call carrying a progressToken.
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
	var env struct {
		Method string
		Params struct {
			Name string
			Meta struct {
				Token any `json:"progressToken"`
			} `json:"_meta"`
		}
	}
	_ = json.Unmarshal(b, &env)
	return env.Method == "tools/call" && env.Params.Name == "exec" && env.Params.Meta.Token != nil, nil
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

func newProgress(ctx context.Context, notify func(int, string) error) *progress {
	p := &progress{ctx: ctx, chunks: make(chan progressChunk, 8), done: make(chan struct{})}
	go func() {
		defer close(p.done)
		tick := time.NewTicker(100 * time.Millisecond)
		defer tick.Stop()
		pending := map[string]*bytes.Buffer{"stdout": {}, "stderr": {}}
		n, failed := 0, false
		flush := func() {
			for _, stream := range []string{"stdout", "stderr"} {
				if b := pending[stream]; b.Len() > 0 {
					n++
					if !failed && ctx.Err() == nil {
						failed = notify(n, stream+" "+strings.ToValidUTF8(b.String(), "\uFFFD")) != nil
					}
					b.Reset()
				}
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
func (p *progress) finish()                        { close(p.chunks); <-p.done }
func (w *progressWriter) Write(b []byte) (int, error) {
	if size := min(len(b), w.remaining); size > 0 {
		w.remaining -= size
		select {
		case w.p.chunks <- progressChunk{w.stream, bytes.Clone(b[:size])}:
		case <-w.p.ctx.Done():
			return 0, w.p.ctx.Err()
		}
	}
	return len(b), nil
}

// StdioTransport accepts JSON whitespace between a message and its line ending.
func StdioTransport(input io.Reader, output io.Writer) *mcp.IOTransport {
	reader, ok := input.(io.ReadCloser)
	if !ok {
		reader = io.NopCloser(input)
	}
	writer, ok := output.(io.WriteCloser)
	if !ok {
		writer = stdioOutput{output}
	}
	lines := bufio.NewScanner(input)
	lines.Buffer(nil, mcp.DefaultMaxLineLength+2)
	return &mcp.IOTransport{Reader: &stdioInput{Closer: reader, lines: lines}, Writer: writer}
}

type stdioOutput struct{ io.Writer }

func (stdioOutput) Close() error { return nil }

type stdioInput struct {
	io.Closer
	lines   *bufio.Scanner
	pending []byte
}

func (r *stdioInput) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if len(r.pending) == 0 {
		if !r.lines.Scan() {
			if err := r.lines.Err(); err != nil {
				return 0, err
			}
			return 0, io.EOF
		}
		line := r.lines.Bytes()
		if len(line) > mcp.DefaultMaxLineLength {
			return 0, bufio.ErrTooLong
		}
		r.pending = append(bytes.TrimRight(line, " \t\r"), '\n')
	}
	n := copy(p, r.pending)
	r.pending = r.pending[n:]
	return n, nil
}
