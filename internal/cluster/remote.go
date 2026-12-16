package cluster

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/hejw/basalt/internal/core/id"
	"github.com/hejw/basalt/internal/core/safefs"
	"github.com/hejw/basalt/internal/core/taskstate"
	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/rpc"
)

// Remote submits one scheduled job per Pipeline stage. The coordinator owns
// the run record, logs and workspace even when consecutive stages land on different nodes.
type Remote struct {
	driver  string
	http    *http.Client
	url     string
	headers http.Header
}

func OpenRemote(name, address, token string, files TLSFiles) (*Remote, error) {
	if name != driver.Container && name != driver.MicroVM && name != driver.Native {
		return nil, fmt.Errorf("unknown remote driver %q", name)
	}
	c, err := OpenController(address, token, files)
	if err != nil {
		return nil, err
	}
	c.driver = name
	return c, nil
}

// OpenController connects to the public v1 API with the same TLS settings as remote stages.
func OpenController(address, token string, files TLSFiles) (*Remote, error) {
	if !endpoint(address) || token == "" {
		return nil, errors.New("remote access requires an HTTPS controller and a bearer token")
	}
	config := &tls.Config{MinVersion: tls.VersionTLS12}
	serverName := "" // The system trust store verifies the hostname from address.
	if files.CA != "" {
		data, err := os.ReadFile(files.CA)
		if err != nil {
			return nil, err
		}
		roots := x509.NewCertPool()
		if !roots.AppendCertsFromPEM(data) {
			return nil, errors.New("invalid controller CA")
		}
		config.RootCAs = roots
		serverName = controllerName
	}
	if files.Cert != "" || files.Key != "" {
		cert, err := tls.LoadX509KeyPair(files.Cert, files.Key)
		if err != nil {
			return nil, err
		}
		config.Certificates = []tls.Certificate{cert}
	}
	return &Remote{http: client(config, serverName), url: address + "/v1", headers: http.Header{"Authorization": []string{"Bearer " + token}}}, nil
}

func (c *Remote) Name() string { return c.driver }

func (c *Remote) Close() { c.http.CloseIdleConnections() }

type ControllerError struct {
	Status int
	Body   []byte
}

const maxControllerDiagnostic = 8192

func (e *ControllerError) Error() string {
	diagnostic := e.Body[:min(len(e.Body), maxControllerDiagnostic)]
	return fmt.Sprintf("controller HTTP %d: %s", e.Status, strings.TrimSpace(string(diagnostic)))
}

// Request sends one JSON request to a resource below /v1.
func (c *Remote) Request(ctx context.Context, method, path, key string, in, out any) error {
	if !strings.HasPrefix(path, "/") || strings.HasPrefix(path, "//") {
		return errors.New("invalid controller resource")
	}
	var body io.Reader
	if in != nil {
		data, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.url+path, body)
	if err != nil {
		return err
	}
	req.Header = c.headers.Clone()
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		// A rejected merge returns its structured list of conflicting paths.
		if resp.StatusCode == http.StatusConflict && method == http.MethodPost &&
			strings.HasPrefix(path, "/sandboxes/") && strings.HasSuffix(path, "/merge") {
			b, err := safefs.ReadLimited(resp.Body, rpc.MaxMessage)
			if err != nil {
				return fmt.Errorf("read controller merge report: %w", err)
			}
			return &ControllerError{Status: resp.StatusCode, Body: b}
		}
		b, _ := io.ReadAll(io.LimitReader(resp.Body, maxControllerDiagnostic))
		return &ControllerError{Status: resp.StatusCode, Body: b}
	}
	data, err := safefs.ReadLimited(resp.Body, rpc.MaxMessage)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, out)
}

func (c *Remote) request(ctx context.Context, method, path, key string, in any) (Task, error) {
	var t Task
	err := c.Request(ctx, method, path, key, in, &t)
	return t, err
}

func (c *Remote) wait(ctx context.Context, address, want string) error {
	tick := time.NewTicker(400 * time.Millisecond)
	defer tick.Stop()
	for {
		t, err := c.request(ctx, http.MethodGet, address, "", nil)
		if err != nil {
			return err
		}
		if t.State == want {
			return nil
		}
		switch t.State {
		case taskstate.Deleted, taskstate.Failed, taskstate.Completed, taskstate.Stopped:
			return fmt.Errorf("remote stage %s: %s %s", t.ID, t.State, t.Failure)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
}

func (c *Remote) RunJob(ctx context.Context, s driver.Spec, streams driver.JobIO) (code int, err error) {
	stage := rpc.StageCommand{Stdin: streams.Stdin, Args: s.Args, WorkingDir: s.WorkingDir, Env: s.Env, Timeout: s.TimeoutSec}
	if err = stage.Validate(); err != nil {
		return -1, err
	}
	spec := Spec{CacheMounts: s.CacheMounts, CacheProject: s.CacheProject, Policy: s.Policy, WorkingDir: s.WorkingDir, Driver: c.driver, Image: s.Image, Kind: "stage", Storage: s.Storage, CPUs: 1, Memory: 512, Disk: 3, Args: s.Args, Timeout: s.TimeoutSec, Network: s.Network}
	if s.CPUs != 0 {
		spec.CPUs = s.CPUs
	}
	if s.MemoryMiB > 0 {
		spec.Memory = s.MemoryMiB
	}
	if s.DiskGiB > 0 {
		spec.Disk = s.DiskGiB
		spec.DiskQuota = spec.backend() == driver.Container
	}
	if spec.Storage == "" && spec.backend() == driver.MicroVM {
		spec.Storage = "nfs"
	}
	if s.Policy != nil {
		if s.CPUs == 0 && s.Policy.CPUs > 0 {
			spec.CPUs = s.Policy.CPUs
		}
		if s.MemoryMiB == 0 && s.Policy.MemoryMiB > 0 {
			spec.Memory = s.Policy.MemoryMiB
		}
		if s.DiskGiB == 0 && s.Policy.DiskGiB > 0 {
			spec.Disk = s.Policy.DiskGiB
		}
	}
	if err = spec.normalize(Principal{}); err != nil {
		return -1, err
	}
	key, err := id.New()
	if err != nil {
		return -1, err
	}
	t, err := c.request(ctx, http.MethodPost, "/sandboxes", key, spec)
	if err != nil {
		return -1, err
	}
	if !id.Valid(t.ID) {
		return -1, errors.New("controller returned an invalid stage ID")
	}
	stage.Timeout = t.Spec.Timeout
	address := "/sandboxes/" + t.ID
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
		defer cancel()
		_, e := c.request(cleanup, http.MethodDelete, address, "", nil)
		if e == nil {
			e = c.wait(cleanup, address, taskstate.Deleted)
		}
		if e != nil {
			err = errors.Join(err, fmt.Errorf("retire remote stage %s: %w", t.ID, e))
		}
	}()
	if err = c.wait(ctx, address, taskstate.Running); err != nil {
		return -1, err
	}
	transport := rpc.StageClient{HTTP: c.http, URL: c.url + address + "/stage", Headers: c.headers, Delta: true, MaxBytes: int64(t.Spec.Disk) << 30}
	return transport.Run(ctx, stage, streams.WorkspaceDir, streams.Stdout, streams.Stderr)
}
