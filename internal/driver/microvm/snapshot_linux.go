package microvm

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/hejw/basalt/internal/core/id"
	"github.com/hejw/basalt/internal/core/netutil"
	"github.com/hejw/basalt/internal/core/safefs"
	"github.com/hejw/basalt/internal/core/taskstate"
	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/rpc"
)

const opPauseMemory = "pause-memory"
const opCheckpointMemory = "checkpoint-memory"

type CheckpointInfo struct {
	ID           string    `json:"id"`
	Name         string    `json:"name,omitempty"`
	Generation   string    `json:"generation"`
	Parent       string    `json:"parent_checkpoint,omitempty"`
	MemorySHA256 string    `json:"memory_sha256,omitempty"`
	StateSHA256  string    `json:"state_sha256,omitempty"`
	RootSHA256   string    `json:"root_sha256,omitempty"`
	CreatedAt    time.Time `json:"created_at"`
}

func loadCheckpoints(dir string) ([]CheckpointInfo, error) {
	raw, err := os.ReadFile(filepath.Join(dir, "checkpoints.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var list []CheckpointInfo
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, err
	}
	return list, nil
}

func saveCheckpoints(dir string, list []CheckpointInfo) error {
	return safefs.WriteJSON(dir, "checkpoints.json", list)
}

func hasNamedCheckpoint(dir, gen string) bool {
	list, err := loadCheckpoints(dir)
	if err != nil {
		return false
	}
	for _, cp := range list {
		if cp.Generation == gen {
			return true
		}
	}
	return false
}

type memoryCheckpoint struct {
	Generation, Sandbox, Tenant, Owner              string
	Arch, CPU, Kernel, Template, Firecracker, Image string
	CPUs, Memory, Disk                              int
	CacheSeq                                        uint64
	RootSize, RootMtime                             int64
	RootSHA256                                      string
	MemorySHA256                                    string
	StateSHA256                                     string
	Cache                                           bool
}

func (c Config) copyDisk(src, dst string, mode os.FileMode) error {
	if err := c.runTool("cp", "--sparse=always", "--reflink=auto", "--", src, dst); err != nil {
		return err
	}
	st, err := os.Stat(dst)
	if err != nil {
		return err
	}
	if st.Sys().(*syscall.Stat_t).Gid != vmmUID {
		if err := os.Chown(dst, -1, vmmUID); err != nil {
			return err
		}
	}
	if err := os.Chmod(dst, mode); err != nil {
		return err
	}
	return syncPath(dst)
}

func cpuBaseline() (string, error) {
	raw, err := os.ReadFile("/proc/cpuinfo")
	if err != nil {
		return "", err
	}
	var parts []string
	first, _, _ := strings.Cut(string(raw), "\n\n")
	for _, line := range strings.Split(first, "\n") {
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		switch strings.TrimSpace(k) {
		case "vendor_id", "cpu family", "model", "stepping", "flags", "CPU implementer", "CPU architecture", "CPU variant", "CPU part", "CPU revision", "Features":
			parts = append(parts, strings.TrimSpace(k)+"="+strings.TrimSpace(v))
		}
	}
	if len(parts) == 0 {
		return "", errors.New("cannot determine host CPU snapshot compatibility")
	}
	return strings.Join(parts, "\n"), nil
}

func (s *supervisor) checkpointDescription() (memoryCheckpoint, error) {
	t := s.task
	if t.Spec == nil || t.Spec.Mode != driver.ModeSession {
		return memoryCheckpoint{}, errors.New("memory snapshot requires a session")
	}
	cpu, err := cpuBaseline()
	if err != nil {
		return memoryCheckpoint{}, err
	}
	vmm, err := digest(s.config.VM.Firecracker)
	if err != nil {
		return memoryCheckpoint{}, err
	}
	st, err := os.Stat(filepath.Join(s.store.task(t.ID), "root.ext4"))
	if err != nil {
		return memoryCheckpoint{}, err
	}
	kernel, err := s.config.KernelDigest()
	if err != nil {
		return memoryCheckpoint{}, err
	}
	return memoryCheckpoint{RootSize: st.Size(), RootMtime: st.ModTime().UnixNano(), Sandbox: t.ID, Tenant: t.Spec.Tenant, Owner: t.Spec.Owner, Arch: runtime.GOARCH, CPU: cpu, Kernel: kernel,
		Template: t.TemplateVersion, Firecracker: vmm, Image: t.ImageKey, CPUs: t.CPUs, Memory: t.Memory, Disk: t.Disk, Cache: len(t.Spec.CacheMounts) > 0}, nil
}

func (m *machine) api(ctx context.Context, method, path string, input any) error {
	data, err := json.Marshal(input)
	if err != nil {
		return err
	}
	tr := &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", filepath.Join(m.jail, "api.sock"))
	}}
	defer tr.CloseIdleConnections()
	req, err := http.NewRequestWithContext(ctx, method, "http://firecracker"+path, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := tr.RoundTrip(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode/100 != 2 {
		msg, _ := io.ReadAll(io.LimitReader(res.Body, 2048))
		return fmt.Errorf("Firecracker %s %s: %s: %s", method, path, res.Status, strings.TrimSpace(string(msg)))
	}
	return nil
}

func (m *machine) postRestore(ctx context.Context, prev uint64) error {
	req := rpc.PostRestore{Entropy: make([]byte, 32), UnixNano: time.Now().UnixNano(), CacheSeq: prev + 1, CA: m.ca}
	if _, err := rand.Read(req.Entropy); err != nil {
		return err
	}
	data, err := json.Marshal(req)
	if err != nil {
		return err
	}
	_, err = m.guest.Call(ctx, rpc.Request{Op: rpc.OpPostRestore, Data: data})
	if err == nil {
		m.cacheSeq = req.CacheSeq
	}
	return err
}

// Seal admission without cancelling a resident process or a cache checkout.
func (s *supervisor) pauseMemory(tools, admin *toolServer) (err error) {
	m := s.machine
	if !m.snapshotAPI {
		return errors.New("VM was started without a snapshot API")
	}
	ctx, cancel := context.WithTimeout(context.Background(), stopTimeout)
	defer cancel()
	desc, err := s.checkpointDescription()
	if err != nil {
		return err
	}
	reply, err := m.guest.Call(ctx, rpc.Request{Op: rpc.OpSnapshotSupport})
	if err != nil || reply.Stdout != rpc.OpSnapshotSupport {
		return errors.New("guest does not support memory snapshots")
	}
	tools.mu.Lock()
	if tools.cachedProcesses > 0 {
		tools.mu.Unlock()
		return errors.New("active dependency cache lease")
	}
	tools.closed = true
	tools.mu.Unlock()
	admin.mu.Lock()
	admin.closed = true
	admin.mu.Unlock()
	defer func() {
		if err != nil && s.task.State != taskstate.Faulted {
			tools.mu.Lock()
			tools.closed = false
			tools.mu.Unlock()
			admin.mu.Lock()
			admin.closed = false
			admin.mu.Unlock()
		}
	}()
	tools.active.Wait()
	admin.active.Wait()
	branch, err := branchLock(ctx, s.store.task(s.task.ID), false)
	if err != nil {
		return err
	}
	defer branch.Close()
	if err = m.deleteGuestCaches(ctx, m.pendingDeletes); err != nil {
		return err
	}
	gen, err := id.New()
	if err != nil {
		return err
	}
	dir := filepath.Join(s.store.task(s.task.ID), "memory-"+gen)
	if err = os.Mkdir(dir, 0700); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = os.RemoveAll(dir)
		}
	}()
	desc.Generation, desc.CacheSeq = gen, m.cacheSeq
	if _, err = m.guest.Call(ctx, rpc.Request{Op: rpc.OpQuiesce}); err != nil {
		return err
	}
	proxyClosed := false
	paused := false
	defer func() {
		if err == nil {
			return
		}
		back, stop := context.WithTimeout(context.Background(), 10*time.Second)
		defer stop()
		if paused {
			if e := m.api(back, "PATCH", "/vm", map[string]string{"state": "Resumed"}); e != nil {
				s.task.State = taskstate.Faulted
				err = errors.Join(err, e)
				return
			}
		}
		if proxyClosed {
			if e := m.startProxy(s.config, s.task); e != nil {
				s.task.State = taskstate.Faulted
				err = errors.Join(err, e)
				return
			}
		}
		if e := m.postRestore(back, m.cacheSeq); e != nil {
			s.task.State = taskstate.Faulted
			err = errors.Join(err, e)
		}
	}()
	if m.proxy != nil {
		if err = m.proxy.Close(); err != nil {
			return err
		}
		m.proxy = nil
		proxyClosed = true
	}
	if err = m.api(ctx, "PATCH", "/vm", map[string]string{"state": "Paused"}); err != nil {
		return err
	}
	paused = true
	mem, state := "mem-"+gen, "state-"+gen
	defer os.Remove(filepath.Join(m.jail, mem))
	defer os.Remove(filepath.Join(m.jail, state))
	if err = m.api(ctx, "PUT", "/snapshot/create", map[string]string{"snapshot_type": "Full", "mem_file_path": "/" + mem, "snapshot_path": "/" + state}); err != nil {
		return err
	}
	files := map[string]string{"memory": filepath.Join(m.jail, mem), "state": filepath.Join(m.jail, state), "root.ext4": filepath.Join(s.store.task(s.task.ID), "root.ext4")}
	if desc.Cache {
		files["cache.ext4"] = filepath.Join(m.jail, "cache.ext4")
	}
	for name, src := range files {
		if err = s.config.copyDisk(src, filepath.Join(dir, name), 0440); err != nil {
			return err
		}
	}
	st, err := os.Stat(files["root.ext4"])
	if err != nil {
		return err
	}
	desc.RootSize, desc.RootMtime = st.Size(), st.ModTime().UnixNano()
	desc.RootSHA256, err = digest(filepath.Join(dir, "root.ext4"))
	if err != nil {
		return err
	}
	desc.MemorySHA256, err = digest(filepath.Join(dir, "memory"))
	if err != nil {
		return err
	}
	desc.StateSHA256, err = digest(filepath.Join(dir, "state"))
	if err != nil {
		return err
	}
	if err = safefs.WriteJSON(dir, "checkpoint.json", desc); err != nil {
		return err
	}
	if err = syncPath(s.store.task(s.task.ID)); err != nil {
		return err
	}
	// Retain the exact RAM and VMM state already written by the jailer.
	// Remote storage remains authoritative when resuming on a different node.
	local := s.localCheckpoint(gen)
	if os.MkdirAll(local, 0700) == nil {
		for target, source := range map[string]string{"memory": mem, "state": state} {
			from := filepath.Join(m.jail, source)
			if e := os.Chmod(from, 0440); e != nil || os.Rename(from, filepath.Join(local, target)) != nil {
				os.RemoveAll(local)
				break
			}
		}
	}
	s.task.Checkpoint, s.task.State, s.task.ResumeMode = gen, taskstate.Paused, ""
	return nil
}

func (s *supervisor) localCheckpoint(generation string) string {
	return filepath.Join(s.config.VM.JailBase, ".checkpoints", s.task.ID, generation)
}

func (s *supervisor) prepareResume() error {
	t, m := s.task, s.machine
	if !id.Valid(t.Checkpoint) {
		return errors.New("missing complete memory checkpoint")
	}
	dir := filepath.Join(s.store.task(t.ID), "memory-"+t.Checkpoint)
	raw, err := os.ReadFile(filepath.Join(dir, "checkpoint.json"))
	if err != nil {
		return err
	}
	var saved memoryCheckpoint
	if err = json.Unmarshal(raw, &saved); err != nil {
		return err
	}
	want, err := s.checkpointDescription()
	if err != nil {
		return err
	}
	if saved.Generation != t.Checkpoint || saved.Sandbox != t.ID || saved.Tenant != want.Tenant || saved.Owner != want.Owner ||
		saved.Image != t.ImageKey || saved.Disk != t.Disk || saved.Cache != want.Cache || saved.Arch != want.Arch || saved.RootSize != want.RootSize {
		return errors.New("memory checkpoint ownership or disk layout mismatch")
	}
	m.checkpointDir = dir
	want.Generation, want.CacheSeq, want.RootSHA256, want.MemorySHA256, want.StateSHA256 = saved.Generation, saved.CacheSeq, saved.RootSHA256, saved.MemorySHA256, saved.StateSHA256
	compatible := saved == want && s.config.TemplateVersion == t.TemplateVersion
	if compatible && saved.RootSHA256 != "" {
		got, err := digest(filepath.Join(s.store.task(t.ID), "root.ext4"))
		if err != nil {
			return err
		}
		if got != saved.RootSHA256 {
			compatible = false
		}
	}
	if !compatible {
		if s.resume != "allow-disk" {
			return errors.New("incompatible memory checkpoint")
		}
		if err = s.restoreRoot(); err != nil {
			return err
		}
		s.task.ResumeMode = "disk"
		return nil
	}
	m.restore = &saved
	s.task.ResumeMode = "memory"
	return nil
}

func (s *supervisor) restoreRoot() error {
	dir := s.store.task(s.task.ID)
	f, err := os.CreateTemp(dir, ".restore-root-")
	if err != nil {
		return err
	}
	path := f.Name()
	defer os.Remove(path)
	if err = f.Close(); err != nil {
		return err
	}
	if err = s.config.copyDisk(filepath.Join(s.machine.checkpointDir, "root.ext4"), path, 0660); err != nil {
		return err
	}
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	raw, err := os.ReadFile(filepath.Join(s.machine.checkpointDir, "checkpoint.json"))
	if err != nil {
		return err
	}
	var saved memoryCheckpoint
	if err = json.Unmarshal(raw, &saved); err != nil {
		return err
	}
	if info.Size() != saved.RootSize || saved.RootSHA256 == "" {
		return errors.New("checkpoint lacks a verified root disk")
	}
	got, err := digest(path)
	if err != nil {
		return err
	}
	if got != saved.RootSHA256 {
		return errors.New("checkpoint root disk SHA-256 mismatch")
	}
	ts := time.Unix(0, saved.RootMtime)
	if err = os.Chtimes(path, ts, ts); err != nil {
		return err
	}
	if err = os.Rename(path, filepath.Join(dir, "root.ext4")); err != nil {
		return err
	}
	return syncPath(dir)
}

func (s *supervisor) rollbackResume() error {
	if err := s.restoreRoot(); err != nil {
		return err
	}
	s.task.State, s.task.Host, s.task.ResumeMode = taskstate.Paused, "", ""
	return save(s.store.task(s.task.ID), s.task)
}

func (s *supervisor) loadMemory() error {
	m := s.machine
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for {
		if _, err := os.Stat(filepath.Join(m.jail, "api.sock")); err == nil {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-m.done:
			return fmt.Errorf("restore VMM exited: %s", m.logs.String())
		case <-time.After(time.Millisecond):
		}
	}
	dir := m.checkpointDir
	verifyPair := func(base string) bool {
		if m.restore.MemorySHA256 != "" {
			if got, err := digest(filepath.Join(base, "memory")); err != nil || got != m.restore.MemorySHA256 {
				return false
			}
		}
		if m.restore.StateSHA256 != "" {
			if got, err := digest(filepath.Join(base, "state")); err != nil || got != m.restore.StateSHA256 {
				return false
			}
		}
		return true
	}
	local := s.localCheckpoint(m.restore.Generation)
	if _, err := os.Stat(filepath.Join(local, "memory")); err == nil {
		if _, err := os.Stat(filepath.Join(local, "state")); err == nil && verifyPair(local) {
			dir = local
		}
	}
	if dir == m.checkpointDir && !verifyPair(dir) {
		return errors.New("checkpoint memory or state SHA-256 mismatch")
	}
	if err := m.bind(filepath.Join(dir, "state"), "state", true); err != nil {
		return err
	}
	backend := map[string]string{"backend_type": "File", "backend_path": "/memory"}
	if s.config.MemoryBackend == "Uffd" {
		pager, err := startPageServer(m.jail, filepath.Join(dir, "memory"), func(err error) {
			fmt.Fprintf(&m.logs, "memory page service: %v\n", err)
			_ = m.cmd.Process.Kill()
		})
		if err != nil {
			return err
		}
		m.pager = pager
		backend = map[string]string{"backend_type": "Uffd", "backend_path": "/pages.sock"}
	} else if err := m.bind(filepath.Join(dir, "memory"), "memory", true); err != nil {
		return err
	}
	if err := m.api(ctx, "PUT", "/snapshot/load", map[string]any{"snapshot_path": "/state", "mem_backend": backend}); err != nil {
		return err
	}
	if err := m.api(ctx, "PATCH", "/vm", map[string]string{"state": "Resumed"}); err != nil {
		return err
	}
	return m.postRestore(ctx, m.restore.CacheSeq)
}

func PauseContext(ctx context.Context, key string) error {
	if !id.Valid(key) {
		return os.ErrInvalid
	}
	_, err := rpc.Local(filepath.Join(netutil.RunDir, key, "control.sock")).Call(ctx, rpc.Request{Op: opPauseMemory})
	return err
}

func (s *supervisor) checkpointMemory(tools, admin *toolServer, cpID, name string) (info CheckpointInfo, err error) {
	if !id.Valid(cpID) {
		return info, os.ErrInvalid
	}
	m := s.machine
	if !m.snapshotAPI || m.guest == nil {
		return info, errors.New("memory snapshots require a session running the snapshot-capable guest")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if _, err := m.guest.Call(ctx, rpc.Request{Op: rpc.OpSnapshotSupport}); err != nil {
		return info, fmt.Errorf("guest does not support memory snapshots: %w", err)
	}
	desc, err := s.checkpointDescription()
	if err != nil {
		return info, err
	}
	tools.mu.Lock()
	if tools.cachedProcesses > 0 {
		tools.mu.Unlock()
		return info, errors.New("cannot checkpoint a session with active cache-mounted background processes")
	}
	tools.closed = true
	tools.mu.Unlock()
	admin.mu.Lock()
	admin.closed = true
	admin.mu.Unlock()
	reopen := func() {
		tools.mu.Lock()
		tools.closed = false
		tools.mu.Unlock()
		admin.mu.Lock()
		admin.closed = false
		admin.mu.Unlock()
	}
	defer reopen()
	tools.active.Wait()
	admin.active.Wait()
	lock, err := branchLock(ctx, s.store.task(s.task.ID), false)
	if err != nil {
		return info, err
	}
	defer lock.Close()
	if err := m.deleteGuestCaches(ctx, m.pendingDeletes); err != nil {
		return info, err
	}
	gen, err := id.New()
	if err != nil {
		return info, err
	}
	desc.Generation, desc.CacheSeq = gen, m.cacheSeq
	dir := filepath.Join(s.store.task(s.task.ID), "memory-"+gen)
	if err := os.Mkdir(dir, 0700); err != nil {
		return info, err
	}
	defer func() {
		if err != nil {
			_ = os.RemoveAll(dir)
		}
	}()
	if _, err = m.guest.Call(ctx, rpc.Request{Op: rpc.OpQuiesce}); err != nil {
		return info, err
	}
	paused, proxyClosed := false, false
	defer func() {
		back, stop := context.WithTimeout(context.Background(), 30*time.Second)
		defer stop()
		if paused {
			if e := m.api(back, "PATCH", "/vm", map[string]string{"state": "Resumed"}); e != nil {
				s.task.State = taskstate.Faulted
				err = errors.Join(err, e)
				return
			}
		}
		if proxyClosed {
			if e := m.startProxy(s.config, s.task); e != nil {
				s.task.State = taskstate.Faulted
				err = errors.Join(err, e)
				return
			}
		}
		if e := m.postRestore(back, m.cacheSeq); e != nil {
			s.task.State = taskstate.Faulted
			err = errors.Join(err, e)
		}
	}()
	if m.proxy != nil {
		if err = m.proxy.Close(); err != nil {
			return info, err
		}
		m.proxy = nil
		proxyClosed = true
	}
	if err = m.api(ctx, "PATCH", "/vm", map[string]string{"state": "Paused"}); err != nil {
		return info, err
	}
	paused = true
	mem, state := "mem-"+gen, "state-"+gen
	defer os.Remove(filepath.Join(m.jail, mem))
	defer os.Remove(filepath.Join(m.jail, state))
	if err = m.api(ctx, "PUT", "/snapshot/create", map[string]string{"snapshot_type": "Full", "mem_file_path": "/" + mem, "snapshot_path": "/" + state}); err != nil {
		return info, err
	}
	files := map[string]string{"memory": filepath.Join(m.jail, mem), "state": filepath.Join(m.jail, state), "root.ext4": filepath.Join(s.store.task(s.task.ID), "root.ext4")}
	if desc.Cache {
		files["cache.ext4"] = filepath.Join(m.jail, "cache.ext4")
	}
	for fname, src := range files {
		if err = s.config.copyDisk(src, filepath.Join(dir, fname), 0440); err != nil {
			return info, err
		}
	}
	st, err := os.Stat(files["root.ext4"])
	if err != nil {
		return info, err
	}
	desc.RootSize, desc.RootMtime = st.Size(), st.ModTime().UnixNano()
	if desc.RootSHA256, err = digest(filepath.Join(dir, "root.ext4")); err != nil {
		return info, err
	}
	if desc.MemorySHA256, err = digest(filepath.Join(dir, "memory")); err != nil {
		return info, err
	}
	if desc.StateSHA256, err = digest(filepath.Join(dir, "state")); err != nil {
		return info, err
	}
	if err = safefs.WriteJSON(dir, "checkpoint.json", desc); err != nil {
		return info, err
	}
	taskDir := s.store.task(s.task.ID)
	list, err := loadCheckpoints(taskDir)
	if err != nil {
		return info, err
	}
	parent := ""
	if len(list) > 0 {
		parent = list[len(list)-1].ID
	}
	info = CheckpointInfo{
		ID: cpID, Name: name, Generation: gen, Parent: parent,
		MemorySHA256: desc.MemorySHA256, StateSHA256: desc.StateSHA256, RootSHA256: desc.RootSHA256,
		CreatedAt: time.Now().UTC(),
	}
	list = append(list, info)
	if err = saveCheckpoints(taskDir, list); err != nil {
		return info, err
	}
	if err = syncPath(taskDir); err != nil {
		return info, err
	}
	local := s.localCheckpoint(gen)
	if os.MkdirAll(local, 0700) == nil {
		for target, source := range map[string]string{"memory": mem, "state": state} {
			from := filepath.Join(m.jail, source)
			if e := os.Chmod(from, 0440); e != nil || os.Rename(from, filepath.Join(local, target)) != nil {
				os.RemoveAll(local)
				break
			}
		}
	}
	return info, nil
}

func CheckpointContext(ctx context.Context, key, cpID, name string) (CheckpointInfo, error) {
	if !id.Valid(key) || !id.Valid(cpID) {
		return CheckpointInfo{}, os.ErrInvalid
	}
	res, err := rpc.Local(filepath.Join(netutil.RunDir, key, "control.sock")).Call(ctx, rpc.Request{Op: opCheckpointMemory, Path: cpID, Cursor: name})
	if err != nil {
		return CheckpointInfo{}, err
	}
	var info CheckpointInfo
	if err := json.Unmarshal(res.Data, &info); err != nil {
		return CheckpointInfo{}, err
	}
	return info, nil
}

func (c Config) Rewind(key, checkpointID string) error {
	if !id.Valid(key) || !id.Valid(checkpointID) {
		return os.ErrInvalid
	}
	store, t, err := c.Find(key)
	if err != nil {
		return err
	}
	defer store.Close()
	if t.State == taskstate.Running {
		stopCtx, cancel := context.WithTimeout(context.Background(), stopTimeout)
		_, stopErr := rpc.Local(filepath.Join(netutil.RunDir, key, "control.sock")).Call(stopCtx, rpc.Request{Op: rpc.OpShutdown})
		cancel()
		if stopErr != nil {
			return stopErr
		}
		t, err = store.load(key)
		if err != nil {
			return err
		}
	}
	taskDir := store.task(key)
	list, err := loadCheckpoints(taskDir)
	if err != nil {
		return err
	}
	var target *CheckpointInfo
	for i := range list {
		if list[i].ID == checkpointID {
			target = &list[i]
			break
		}
	}
	if target == nil {
		return errors.New("checkpoint not found")
	}
	cpDir := filepath.Join(taskDir, "memory-"+target.Generation)
	if target.RootSHA256 != "" {
		got, err := digest(filepath.Join(cpDir, "root.ext4"))
		if err != nil || got != target.RootSHA256 {
			return errors.New("checkpoint root disk SHA-256 mismatch")
		}
	}
	if err := c.copyDisk(filepath.Join(cpDir, "root.ext4"), filepath.Join(taskDir, "root.ext4"), 0660); err != nil {
		return err
	}
	t.Checkpoint = target.Generation
	t.State = taskstate.Paused
	t.ResumeMode = ""
	if err := save(taskDir, t); err != nil {
		return err
	}
	return c.Resume(key, false)
}

func (b *Backend) ForkFromCheckpoint(ctx context.Context, parent, checkpointID string, children []string) error {
	if err := driver.ValidateFork(parent, children); err != nil {
		return err
	}
	if !id.Valid(checkpointID) {
		return os.ErrInvalid
	}
	s, pt, err := b.Config.Find(parent)
	if err != nil {
		return err
	}
	defer s.Close()
	parentDir := s.task(parent)
	list, err := loadCheckpoints(parentDir)
	if err != nil {
		return err
	}
	var target *CheckpointInfo
	for i := range list {
		if list[i].ID == checkpointID {
			target = &list[i]
			break
		}
	}
	if target == nil {
		return errors.New("checkpoint not found")
	}
	srcCP := filepath.Join(parentDir, "memory-"+target.Generation)
	raw, err := os.ReadFile(filepath.Join(srcCP, "checkpoint.json"))
	if err != nil {
		return err
	}
	var saved memoryCheckpoint
	if err := json.Unmarshal(raw, &saved); err != nil {
		return err
	}
	for _, child := range children {
		cdir := s.task(child)
		if err := os.MkdirAll(cdir, 0700); err != nil {
			return err
		}
		if err := b.Config.copyDisk(filepath.Join(srcCP, "root.ext4"), filepath.Join(cdir, "root.ext4"), 0660); err != nil {
			return err
		}
		dstCP := filepath.Join(cdir, "memory-"+target.Generation)
		if err := os.MkdirAll(dstCP, 0700); err != nil {
			return err
		}
		for _, fname := range []string{"memory", "state", "root.ext4"} {
			if err := b.Config.copyDisk(filepath.Join(srcCP, fname), filepath.Join(dstCP, fname), 0440); err != nil {
				return err
			}
		}
		childSaved := saved
		childSaved.Sandbox = child
		if err := safefs.WriteJSON(dstCP, "checkpoint.json", childSaved); err != nil {
			return err
		}
		ct := pt
		ct.ID = child
		ct.Checkpoint = target.Generation
		ct.State = taskstate.Paused
		ct.ResumeMode = ""
		if ct.Spec != nil {
			specCopy := *ct.Spec
			specCopy.ID = child
			specCopy.ForkParent = parent
			ct.Spec = &specCopy
		}
		if err := save(cdir, ct); err != nil {
			return err
		}
		if err := b.Config.Resume(child, false); err != nil {
			return err
		}
	}
	return nil
}

func (c Config) Resume(key string, allowDisk bool) error {
	store, t, err := c.Find(key)
	if err != nil {
		return err
	}
	store.Close()
	if t.State != taskstate.Paused || c.launch == nil {
		return errors.New("memory resume requires a paused session and supervisor")
	}
	mode := "memory"
	if allowDisk {
		mode = "allow-disk"
	}
	uid := 0
	if !t.ClusterManaged {
		uid, err = OperatorUID()
		if err != nil {
			return err
		}
	}
	return c.launch(t.Storage, key, uid, mode)
}
