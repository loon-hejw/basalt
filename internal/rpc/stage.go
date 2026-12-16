package rpc

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/hejw/basalt/internal/core/filetree"
	"github.com/hejw/basalt/internal/core/safefs"
)

const StagePath = "/pipeline-stage"
const StageFormat = "basalt-stage-v1"

const stdinContentType = "application/vnd.basalt.stage-stdin"
const StageLimitHeader = "X-Basalt-Stage-Bytes"

type StageCommand struct {
	Stdin       io.Reader `json:"-"`
	WorkspaceAt string    `json:"workspace_at,omitempty"`
	Args        []string  `json:"args"`
	Env         []string  `json:"env,omitempty"`
	WorkingDir  string    `json:"working_dir,omitempty"`
	Timeout     int       `json:"timeout_seconds,omitempty"`
}

func (s StageCommand) Validate() error {
	if err := (Request{Op: OpExec, Args: s.Args, Timeout: s.Timeout, Env: s.Env, WorkingDir: s.WorkingDir}).ValidateTool(); err != nil {
		return err
	}
	if s.WorkspaceAt != "" && s.WorkspaceAt != s.WorkingDir {
		return errors.New("invalid stage workspace mount")
	}
	return safefs.WorkspaceTarget(s.WorkspaceAt)
}

// ReadStageCommand consumes only the bounded command metadata. Framed requests
// leave stdin on the request body so the controller and worker can stream it.
func ReadStageCommand(w http.ResponseWriter, r *http.Request) (StageCommand, error) {
	var cmd StageCommand
	var metadata io.Reader = http.MaxBytesReader(w, r.Body, MaxMessage)
	if r.Header.Get("Content-Type") == stdinContentType {
		_ = http.NewResponseController(w).EnableFullDuplex()
		var length uint32
		if err := binary.Read(r.Body, binary.BigEndian, &length); err != nil || length > MaxMessage {
			return cmd, errors.New("invalid stage metadata length")
		}
		data := make([]byte, length)
		if _, err := io.ReadFull(r.Body, data); err != nil {
			return cmd, errors.New("incomplete stage metadata")
		}
		metadata = bytes.NewReader(data)
		cmd.Stdin = r.Body
	}
	dec := json.NewDecoder(metadata)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cmd); err != nil || dec.Decode(new(any)) != io.EOF {
		return cmd, errors.New("invalid stage command")
	}
	return cmd, cmd.Validate()
}

func (s StageCommand) RequestBody() (io.Reader, string, error) {
	data, err := json.Marshal(s)
	if err != nil {
		return nil, "", err
	}
	if len(data) > MaxMessage {
		return nil, "", errors.New("stage metadata exceeds message limit")
	}
	if s.Stdin == nil {
		return bytes.NewReader(data), "application/json", nil
	}
	var size [4]byte
	binary.BigEndian.PutUint32(size[:], uint32(len(data)))
	return io.MultiReader(bytes.NewReader(size[:]), bytes.NewReader(data), s.Stdin), stdinContentType, nil
}

type StageHandler struct {
	MaxBytes int64
	Import   func(context.Context, io.Reader, int64) error
	Export   func(context.Context, io.Writer) error
	Run      func(context.Context, StageCommand, io.Writer, io.Writer) (int, error)
}

type frame struct {
	Result  json.RawMessage `json:"result,omitempty"`
	Channel string          `json:"channel"`
	Data    []byte          `json:"data,omitempty"`
	Code    int             `json:"code,omitempty"`
	Error   string          `json:"error,omitempty"`
}

type output struct {
	mu     sync.Mutex
	w      http.ResponseWriter
	cancel context.CancelFunc
	sent   bool
	closed bool
}

func (o *output) send(f frame) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.sendLocked(f)
}

func (o *output) sendLocked(f frame) error {
	if o.closed {
		return io.ErrClosedPipe
	}
	o.closed = f.Channel == "result" || f.Channel == "exit"
	o.sent = true
	err := json.NewEncoder(o.w).Encode(f)
	if err == nil {
		err = http.NewResponseController(o.w).Flush()
	}
	if err != nil && o.cancel != nil {
		o.cancel()
	}
	return err
}

type channel struct {
	o    *output
	name string
}

func (c channel) Write(p []byte) (int, error) {
	n := 0
	for len(p) > 0 {
		k := min(len(p), 16<<10)
		if err := c.o.send(frame{Channel: c.name, Data: p[:k]}); err != nil {
			return n, err
		}
		p = p[k:]
		n += k
	}
	return n, nil
}

func (s StageHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodPut:
		if s.MaxBytes > 0 && r.ContentLength > s.MaxBytes {
			http.Error(w, filetree.ErrArchiveLimit.Error(), 413)
			return
		}
		if err := s.Import(r.Context(), r.Body, s.MaxBytes); err != nil {
			status := 400
			if errors.Is(err, filetree.ErrArchiveLimit) {
				status = 413
			}
			http.Error(w, err.Error(), status)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	case http.MethodGet:
		w.Header().Set("Content-Type", "application/gzip")
		if err := s.Export(r.Context(), w); err != nil {
			panic(http.ErrAbortHandler)
		}
	case http.MethodPost:
		cmd, err := ReadStageCommand(w, r)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/x-ndjson")
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		out := &output{w: w, cancel: cancel}
		status, err := s.Run(ctx, cmd, channel{out, "stdout"}, channel{out, "stderr"})
		end := frame{Channel: "exit", Code: status}
		if err != nil {
			end.Error = err.Error()
		}
		_ = out.send(end)
	default:
		http.Error(w, "expected PUT, POST or GET", 405)
	}
}

// StageClient transports build context and artifacts independently of the bounded MCP result.
type StageClient struct {
	HTTP    *http.Client
	URL     string
	Headers http.Header
	// Delta negotiates content-addressed transfer on the remote Pipeline link.
	Delta    bool
	MaxBytes int64
}

func (c *Client) Stage() StageClient {
	return StageClient{HTTP: c.http, URL: "http://sandbox" + StagePath}
}

func (c StageClient) request(ctx context.Context, method string, data io.Reader) (*http.Response, error) {
	resp, err := c.send(ctx, method, data)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
		return nil, fmt.Errorf("stage %s: %s: %s", method, resp.Status, strings.TrimSpace(string(b)))
	}
	return resp, nil
}

func (c StageClient) send(ctx context.Context, method string, data io.Reader) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.URL, data)
	if err != nil {
		return nil, err
	}
	req.Header = c.Headers.Clone()
	return c.HTTP.Do(req)
}

func (c StageClient) Run(ctx context.Context, cmd StageCommand, workspace string, stdout, stderr io.Writer) (int, error) {
	if c.MaxBytes <= 0 {
		c.MaxBytes = filetree.DefaultArchiveBytes
	}
	if workspace != "" {
		cmd.WorkspaceAt = cmd.WorkingDir
	}
	if err := cmd.Validate(); err != nil {
		return -1, err
	}
	var transfer *stageTransfer
	if workspace != "" && c.Delta {
		var err error
		transfer, err = c.offerDelta(ctx, workspace)
		if err != nil {
			return -1, err
		}
		if transfer != nil {
			defer transfer.root.Close()
		}
	}
	if workspace != "" && transfer == nil {
		r, w := io.Pipe()
		done := make(chan error, 1)
		go func() {
			err := filetree.PackLimited(w, workspace, StageFormat, nil, c.MaxBytes)
			w.CloseWithError(err)
			done <- err
		}()
		resp, err := c.request(ctx, http.MethodPut, r)
		r.CloseWithError(err)
		if resp != nil {
			resp.Body.Close()
		}
		if err = errors.Join(err, <-done); err != nil {
			return -1, err
		}
	}
	body, contentType, err := cmd.RequestBody()
	if err != nil {
		return -1, err
	}
	post := c
	post.Headers = c.Headers.Clone()
	if post.Headers == nil {
		post.Headers = make(http.Header)
	}
	attachGuestCaches(ctx, post.Headers)
	post.Headers.Set("Content-Type", contentType)
	resp, err := post.request(ctx, http.MethodPost, body)
	if err != nil {
		return -1, fmt.Errorf("stage outcome unknown; execution was not replayed: %w", err)
	}
	defer resp.Body.Close()
	// A stage may emit unbounded total output, but each record must fit this fixed buffer.
	lines := bufio.NewScanner(resp.Body)
	lines.Buffer(make([]byte, 32<<10), MaxMessage)
	for lines.Scan() {
		var f frame
		if err = json.Unmarshal(lines.Bytes(), &f); err != nil {
			return -1, err
		}
		var dst io.Writer
		switch f.Channel {
		case "stdout":
			dst = stdout
		case "stderr":
			dst = stderr
		case "exit":
			if f.Error != "" {
				return -1, errors.New(f.Error)
			}
			if workspace != "" {
				if transfer != nil {
					handled, err := transfer.download(ctx, workspace)
					if handled || err != nil {
						return f.Code, err
					}
				}
				artifacts, e := c.request(ctx, http.MethodGet, nil)
				if e != nil {
					return f.Code, e
				}
				defer artifacts.Body.Close()
				if e = ReplaceStageLimited(workspace, artifacts.Body, c.MaxBytes); e != nil {
					return f.Code, e
				}
			}
			return f.Code, nil
		default:
			return -1, errors.New("invalid stage output channel")
		}
		if dst != nil {
			if _, err = dst.Write(f.Data); err != nil {
				return -1, err
			}
		}
	}
	if err := lines.Err(); err != nil {
		return -1, fmt.Errorf("stage outcome unknown; execution was not replayed: %w", err)
	}
	return -1, errors.New("stage outcome unknown after disconnect; execution was not replayed")
}

// Forward streams a validated stage request and response without buffering a workspace or log.
func (c StageClient) Forward(w http.ResponseWriter, r *http.Request) {
	c.Headers = c.Headers.Clone()
	if c.Headers == nil {
		c.Headers = make(http.Header)
	}
	for _, k := range []string{"Content-Type", StageLimitHeader, StageSyncHeader, StageScopeHeader} {
		if v := r.Header.Get(k); v != "" {
			c.Headers.Set(k, v)
		}
	}
	_ = http.NewResponseController(w).EnableFullDuplex()
	var body io.Reader = r.Body
	if r.Method == http.MethodPost {
		cmd, err := ReadStageCommand(w, r)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var contentType string
		body, contentType, err = cmd.RequestBody()
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		c.Headers.Set("Content-Type", contentType)
	}
	resp, err := c.send(r.Context(), r.Method, body)
	if err != nil {
		status := http.StatusBadGateway
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			status = 413
		}
		http.Error(w, err.Error(), status)
		return
	}
	defer resp.Body.Close()
	w.Header().Set("Content-Type", resp.Header.Get("Content-Type"))
	for _, k := range []string{StageSyncHeader, StageLimitHeader} {
		if v := resp.Header.Get(k); v != "" {
			w.Header().Set(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	buf := make([]byte, 32<<10)
	for {
		n, e := resp.Body.Read(buf)
		if n > 0 {
			if _, err = w.Write(buf[:n]); err != nil {
				return
			}
			if r.Method == http.MethodPost {
				if err = http.NewResponseController(w).Flush(); err != nil {
					return
				}
			}
		}
		if e == io.EOF {
			return
		}
		if e != nil {
			panic(http.ErrAbortHandler)
		}
	}
}

func ReplaceStage(dir string, r io.Reader) error {
	return ReplaceStageLimited(dir, r, filetree.DefaultArchiveBytes)
}

func ReplaceStageLimited(dir string, r io.Reader, limit int64) error {
	tmp, err := os.MkdirTemp(filepath.Dir(dir), ".stage-")
	if err != nil {
		return err
	}
	defer filetree.RemoveTree(tmp)
	if err = filetree.UnpackLimited(r, tmp, StageFormat, limit); err != nil {
		return err
	}
	return filetree.ExchangeDirs(dir, tmp)
}
