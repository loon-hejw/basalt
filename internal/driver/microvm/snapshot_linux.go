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
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/hejw/basalt/internal/core/id"
	"github.com/hejw/basalt/internal/core/safefs"
	"github.com/hejw/basalt/internal/core/storage"
	"github.com/hejw/basalt/internal/core/taskstate"
	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/rpc"
)

const (
	opPauseMemory      = "pause-memory"
	opCheckpointMemory = "checkpoint-memory"
)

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
	var list []CheckpointInfo
	err := storage.ReadJSON(filepath.Join(dir, "checkpoints.json"), &list)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	return list, err
}

func saveCheckpoints(dir string, list []CheckpointInfo) error {
	return safefs.WriteJSON(dir, "checkpoints.json", list)
}

func hasNamedCheckpoint(dir, gen string) bool {
	list, err := loadCheckpoints(dir)
	return err == nil && slices.ContainsFunc(list, func(cp CheckpointInfo) bool { return cp.Generation == gen })
}

type memoryCheckpoint struct {
	Generation, Sandbox, Tenant, Owner              string
	Arch, CPU, Kernel, Template, Firecracker, Image string
	CPUs, Memory, Disk                              int
	CacheSeq                                        uint64
	RootSize, RootMtime                             int64
	RootSHA256, MemorySHA256, StateSHA256           string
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
		if err = os.Chown(dst, -1, vmmUID); err != nil {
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
	for line := range strings.SplitSeq(first, "\n") {
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		switch k = strings.TrimSpace(k); k {
		case "vendor_id", "cpu family", "model", "stepping", "flags", "CPU implementer", "CPU architecture", "CPU variant", "CPU part", "CPU revision", "Features":
			parts = append(parts, k+"="+strings.TrimSpace(v))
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
	return memoryCheckpoint{
		RootSize: st.Size(), RootMtime: st.ModTime().UnixNano(), Sandbox: t.ID, Tenant: t.Spec.Tenant, Owner: t.Spec.Owner,
		Arch: runtime.GOARCH, CPU: cpu, Kernel: kernel, Template: t.TemplateVersion, Firecracker: vmm, Image: t.ImageKey,
		CPUs: t.CPUs, Memory: t.Memory, Disk: t.Disk, Cache: len(t.Spec.CacheMounts) > 0,
	}, nil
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
	if _, err = m.guest.Call(ctx, rpc.Request{Op: rpc.OpPostRestore, Data: data}); err == nil {
		m.cacheSeq = req.CacheSeq
	}
	return err
}

func (s *supervisor) captureMemorySnapshot(tools, admin *toolServer, timeout, resumeTimeout time.Duration, keepPaused bool, commit func(memoryCheckpoint, string) error) (desc memoryCheckpoint, err error) {
	m := s.machine
	if !m.snapshotAPI || m.guest == nil {
		return desc, errors.New("memory snapshots require a session running the snapshot-capable guest")
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if desc, err = s.checkpointDescription(); err != nil {
		return desc, err
	}
	if reply, err := m.guest.Call(ctx, rpc.Request{Op: rpc.OpSnapshotSupport}); err != nil || reply.Stdout != rpc.OpSnapshotSupport {
		return desc, errors.New("guest does not support memory snapshots")
	}
	if err = tools.pause(true); err != nil {
		return desc, err
	}
	_ = admin.pause(false)
	defer func() {
		if (!keepPaused || err != nil) && s.task.State != taskstate.Faulted {
			tools.reopen()
			admin.reopen()
		}
	}()
	tools.active.Wait()
	admin.active.Wait()
	taskDir := s.store.task(s.task.ID)
	lock, err := branchLock(ctx, taskDir, false)
	if err != nil {
		return desc, err
	}
	defer lock.Close()
	if err = m.deleteGuestCaches(ctx, m.pendingDeletes); err != nil {
		return desc, err
	}
	gen, err := id.New()
	if err != nil {
		return desc, err
	}
	dir := filepath.Join(taskDir, "memory-"+gen)
	if err = os.Mkdir(dir, 0700); err != nil {
		return desc, err
	}
	defer func() {
		if err != nil {
			_ = os.RemoveAll(dir)
		}
	}()
	desc.Generation, desc.CacheSeq = gen, m.cacheSeq
	if _, err = m.guest.Call(ctx, rpc.Request{Op: rpc.OpQuiesce}); err != nil {
		return desc, err
	}
	paused, proxyClosed := false, false
	defer func() {
		if keepPaused && err == nil {
			return
		}
		back, stop := context.WithTimeout(context.Background(), resumeTimeout)
		defer stop()
		var e error
		if paused {
			e = m.api(back, "PATCH", "/vm", map[string]string{"state": "Resumed"})
		}
		if e == nil && proxyClosed {
			e = m.startProxy(s.config, s.task)
		}
		if e == nil {
			e = m.postRestore(back, m.cacheSeq)
		}
		if e != nil {
			s.task.State = taskstate.Faulted
			err = errors.Join(err, e)
		}
	}()
	if m.proxy != nil {
		if err = m.proxy.Close(); err != nil {
			return desc, err
		}
		m.proxy, proxyClosed = nil, true
	}
	if err = m.api(ctx, "PATCH", "/vm", map[string]string{"state": "Paused"}); err != nil {
		return desc, err
	}
	paused = true
	mem, state := "mem-"+gen, "state-"+gen
	defer os.Remove(filepath.Join(m.jail, mem))
	defer os.Remove(filepath.Join(m.jail, state))
	if err = m.api(ctx, "PUT", "/snapshot/create", map[string]string{"snapshot_type": "Full", "mem_file_path": "/" + mem, "snapshot_path": "/" + state}); err != nil {
		return desc, err
	}
	files := map[string]string{"memory": filepath.Join(m.jail, mem), "state": filepath.Join(m.jail, state), "root.ext4": filepath.Join(taskDir, "root.ext4")}
	if desc.Cache {
		files["cache.ext4"] = filepath.Join(m.jail, "cache.ext4")
	}
	for fname, src := range files {
		if err = s.config.copyDisk(src, filepath.Join(dir, fname), 0440); err != nil {
			return desc, err
		}
	}
	st, err := os.Stat(files["root.ext4"])
	if err != nil {
		return desc, err
	}
	desc.RootSize, desc.RootMtime = st.Size(), st.ModTime().UnixNano()
	for dst, name := range map[*string]string{&desc.RootSHA256: "root.ext4", &desc.MemorySHA256: "memory", &desc.StateSHA256: "state"} {
		if *dst, err = digest(filepath.Join(dir, name)); err != nil {
			return desc, err
		}
	}
	if err = safefs.WriteJSON(dir, "checkpoint.json", desc); err != nil {
		return desc, err
	}
	if commit != nil {
		if err = commit(desc, taskDir); err != nil {
			return desc, err
		}
	}
	if err = syncPath(taskDir); err != nil {
		return desc, err
	}
	local := s.localCheckpoint(gen)
	if os.MkdirAll(local, 0700) == nil {
		for target, source := range map[string]string{"memory": mem, "state": state} {
			from := filepath.Join(m.jail, source)
			if os.Chmod(from, 0440) != nil || os.Rename(from, filepath.Join(local, target)) != nil {
				os.RemoveAll(local)
				break
			}
		}
	}
	return desc, nil
}

func (s *supervisor) pauseMemory(tools, admin *toolServer) error {
	desc, err := s.captureMemorySnapshot(tools, admin, stopTimeout, 10*time.Second, true, nil)
	if err != nil {
		return err
	}
	s.task.Checkpoint, s.task.State, s.task.ResumeMode = desc.Generation, taskstate.Paused, ""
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
	var saved memoryCheckpoint
	if err := storage.ReadJSON(filepath.Join(dir, "checkpoint.json"), &saved); err != nil {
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
		if got, err := digest(filepath.Join(s.store.task(t.ID), "root.ext4")); err != nil {
			return err
		} else if got != saved.RootSHA256 {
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
	m.restore, s.task.ResumeMode = &saved, "memory"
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
	var saved memoryCheckpoint
	if err = storage.ReadJSON(filepath.Join(s.machine.checkpointDir, "checkpoint.json"), &saved); err != nil {
		return err
	}
	if info.Size() != saved.RootSize || saved.RootSHA256 == "" {
		return errors.New("checkpoint lacks a verified root disk")
	}
	if got, err := digest(path); err != nil {
		return err
	} else if got != saved.RootSHA256 {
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
	if err := pollUntil(ctx, time.Millisecond, func() (bool, error) {
		select {
		case <-m.done:
			return false, fmt.Errorf("restore VMM exited: %s", m.logs.String())
		default:
		}
		_, err := os.Stat(filepath.Join(m.jail, "api.sock"))
		return err == nil, nil
	}); err != nil {
		return err
	}
	dir := m.checkpointDir
	verifyPair := func(base string) bool {
		for name, want := range map[string]string{"memory": m.restore.MemorySHA256, "state": m.restore.StateSHA256} {
			if want != "" {
				if got, err := digest(filepath.Join(base, name)); err != nil || got != want {
					return false
				}
			}
		}
		return true
	}
	if local := s.localCheckpoint(m.restore.Generation); verifyPair(local) {
		if _, e1 := os.Stat(filepath.Join(local, "memory")); e1 == nil {
			if _, e2 := os.Stat(filepath.Join(local, "state")); e2 == nil {
				dir = local
			}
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
	_, err := controlClient(key).Call(ctx, rpc.Request{Op: opPauseMemory})
	return err
}

func (s *supervisor) checkpointMemory(tools, admin *toolServer, cpID, name string) (info CheckpointInfo, err error) {
	if !id.Valid(cpID) {
		return info, os.ErrInvalid
	}
	_, err = s.captureMemorySnapshot(tools, admin, 2*time.Minute, 30*time.Second, false, func(desc memoryCheckpoint, taskDir string) error {
		list, err := loadCheckpoints(taskDir)
		if err != nil {
			return err
		}
		parent := ""
		if len(list) > 0 {
			parent = list[len(list)-1].ID
		}
		info = CheckpointInfo{
			ID: cpID, Name: name, Generation: desc.Generation, Parent: parent,
			MemorySHA256: desc.MemorySHA256, StateSHA256: desc.StateSHA256, RootSHA256: desc.RootSHA256,
			CreatedAt: time.Now().UTC(),
		}
		return saveCheckpoints(taskDir, append(list, info))
	})
	return info, err
}

func findCheckpoint(taskDir, checkpointID string) (*CheckpointInfo, error) {
	list, err := loadCheckpoints(taskDir)
	if err != nil {
		return nil, err
	}
	if i := slices.IndexFunc(list, func(cp CheckpointInfo) bool { return cp.ID == checkpointID }); i >= 0 {
		return &list[i], nil
	}
	return nil, errors.New("checkpoint not found")
}

func CheckpointContext(ctx context.Context, key, cpID, name string) (CheckpointInfo, error) {
	if !id.Valid(key) || !id.Valid(cpID) {
		return CheckpointInfo{}, os.ErrInvalid
	}
	res, err := controlClient(key).Call(ctx, rpc.Request{Op: opCheckpointMemory, Path: cpID, Cursor: name})
	if err != nil {
		return CheckpointInfo{}, err
	}
	var info CheckpointInfo
	return info, json.Unmarshal(res.Data, &info)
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
		_, stopErr := controlClient(key).Call(stopCtx, rpc.Request{Op: rpc.OpShutdown})
		cancel()
		if stopErr != nil {
			return stopErr
		}
		if t, err = store.load(key); err != nil {
			return err
		}
	}
	taskDir := store.task(key)
	target, err := findCheckpoint(taskDir, checkpointID)
	if err != nil {
		return err
	}
	cpDir := filepath.Join(taskDir, "memory-"+target.Generation)
	if target.RootSHA256 != "" {
		if got, err := digest(filepath.Join(cpDir, "root.ext4")); err != nil || got != target.RootSHA256 {
			return errors.New("checkpoint root disk SHA-256 mismatch")
		}
	}
	if err = c.copyDisk(filepath.Join(cpDir, "root.ext4"), filepath.Join(taskDir, "root.ext4"), 0660); err != nil {
		return err
	}
	t.Checkpoint, t.State, t.ResumeMode = target.Generation, taskstate.Paused, ""
	if err = save(taskDir, t); err != nil {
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
	target, err := findCheckpoint(parentDir, checkpointID)
	if err != nil {
		return err
	}
	srcCP := filepath.Join(parentDir, "memory-"+target.Generation)
	var saved memoryCheckpoint
	if err = storage.ReadJSON(filepath.Join(srcCP, "checkpoint.json"), &saved); err != nil {
		return err
	}
	for _, child := range children {
		cdir := s.task(child)
		dstCP := filepath.Join(cdir, "memory-"+target.Generation)
		if err = os.MkdirAll(dstCP, 0700); err != nil {
			return err
		}
		if err = b.Config.copyDisk(filepath.Join(srcCP, "root.ext4"), filepath.Join(cdir, "root.ext4"), 0660); err != nil {
			return err
		}
		for _, fname := range []string{"memory", "state", "root.ext4"} {
			if err = b.Config.copyDisk(filepath.Join(srcCP, fname), filepath.Join(dstCP, fname), 0440); err != nil {
				return err
			}
		}
		childSaved := saved
		childSaved.Sandbox = child
		if err = safefs.WriteJSON(dstCP, "checkpoint.json", childSaved); err != nil {
			return err
		}
		ct := pt
		ct.ID, ct.Checkpoint, ct.State, ct.ResumeMode = child, target.Generation, taskstate.Paused, ""
		if ct.Spec != nil {
			sp := *ct.Spec
			sp.ID, sp.ForkParent = child, parent
			ct.Spec = &sp
		}
		if err = save(cdir, ct); err != nil {
			return err
		}
		if err = b.Config.Resume(child, false); err != nil {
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
		if uid, err = OperatorUID(); err != nil {
			return err
		}
	}
	return c.launch(t.Storage, key, uid, mode)
}
