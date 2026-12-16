package rpc

import (
	"container/heap"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/hejw/basalt/internal/core/id"
	"github.com/hejw/basalt/internal/core/safefs"
	"golang.org/x/sys/unix"
)

const (
	OpTree = "workspace_tree"
	OpLogs = "execution_logs"
	OpLog  = "execution_log"
)

func (r Request) ReadOnly() bool {
	return r.Op == OpRead || r.Op == OpTree || r.Op == OpLog || r.Op == OpLogs || r.Op == OpProcessList || r.Op == OpProcessRead || r.Op == OpProcessCapabilities
}

type TreeEntry struct {
	Name string `json:"name"`
	Kind string `json:"kind"`
}

type TreePage struct {
	Entries []TreeEntry `json:"entries"`
	Next    string      `json:"next,omitempty"`
}

// DirectoryTree traverses only physical directories below the workspace.
// A symlink is visible as a link but may not act as a second directory name.
func DirectoryTree(root *os.Root, r Request, permit func(string) bool) (Result, error) {
	if err := r.ValidateTool(); err != nil {
		return Result{}, err
	}
	if permit != nil && !permit(path.Join(Workspace, r.Path)) {
		return Result{}, os.ErrPermission
	}
	dir, err := root.Open(".")
	if err != nil {
		return Result{}, err
	}
	for _, part := range strings.Split(r.Path, "/") {
		fd, e := unix.Openat(int(dir.Fd()), part, unix.O_NOFOLLOW|unix.O_DIRECTORY|unix.O_RDONLY|unix.O_CLOEXEC, 0)
		dir.Close()
		if e != nil {
			return Result{}, e
		}
		dir = os.NewFile(uintptr(fd), part)
	}
	defer dir.Close()
	entries, err := firstPage(dir, func(e os.DirEntry) bool {
		return e.Name() > r.Cursor && (permit == nil || permit(path.Join(Workspace, r.Path, e.Name())))
	})
	if err != nil {
		return Result{}, err
	}
	page := TreePage{Entries: []TreeEntry{}}
	for _, e := range entries {
		if len(page.Entries) == 256 {
			page.Next = page.Entries[len(page.Entries)-1].Name
			break
		}
		kind := "file"
		if e.IsDir() {
			kind = "directory"
		} else if e.Type()&os.ModeSymlink != 0 {
			kind = "symlink"
		}
		page.Entries = append(page.Entries, TreeEntry{Name: e.Name(), Kind: kind})
	}
	b, err := json.Marshal(page)
	return Result{Data: b}, err
}

// RecordExec stores the same bounded output that the caller is allowed to see.
// Its parent is operator-owned, outside the sandbox's writable workspace.
func RecordExec(taskDir string, run func() (Result, error)) (Result, error) {
	key, err := id.New()
	if err != nil {
		return Result{}, err
	}
	dir := filepath.Join(taskDir, "exec-logs")
	if err = os.MkdirAll(dir, 0700); err != nil {
		return Result{}, err
	}
	res, err := run()
	if err != nil {
		return res, err
	}
	res.ExecutionID = key
	lock, err := os.Open(dir)
	if err != nil {
		return res, err
	}
	defer lock.Close()
	if err = unix.Flock(int(lock.Fd()), unix.LOCK_EX); err != nil {
		return res, err
	}
	if err = safefs.WriteJSON(dir, key+".json", res); err != nil {
		return res, fmt.Errorf("command completed, saving log: %w", err)
	}
	return res, trimLogs(lock, key+".json")
}

type LogEntry struct {
	ID       string    `json:"id"`
	Finished time.Time `json:"finished_at"`
}

func ExecutionLogs(taskDir string, r Request) (Result, error) {
	if err := r.ValidateTool(); err != nil {
		return Result{}, err
	}
	dir := filepath.Join(taskDir, "exec-logs")
	if r.Op == OpLog {
		root, err := os.OpenRoot(dir)
		if err != nil {
			return Result{}, err
		}
		defer root.Close()
		b, err := safefs.ReadFile(root, r.Path+".json")
		return Result{Data: b}, err
	}
	var items []os.DirEntry
	f, err := os.Open(dir)
	if err == nil {
		defer f.Close()
		if err := unix.Flock(int(f.Fd()), unix.LOCK_SH); err != nil {
			return Result{}, err
		}
		items, err = firstPage(f, func(e os.DirEntry) bool {
			key, ok := strings.CutSuffix(e.Name(), ".json")
			return ok && id.Valid(key) && key > r.Cursor
		})
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return Result{}, err
	}
	type page struct {
		Entries []LogEntry `json:"entries"`
		Next    string     `json:"next,omitempty"`
	}
	out := page{Entries: []LogEntry{}}
	for _, item := range items {
		key, ok := strings.CutSuffix(item.Name(), ".json")
		if !ok || !id.Valid(key) || key <= r.Cursor {
			continue
		}
		if len(out.Entries) == 256 {
			out.Next = out.Entries[len(out.Entries)-1].ID
			break
		}
		st, err := item.Info()
		if err != nil {
			return Result{}, err
		}
		out.Entries = append(out.Entries, LogEntry{key, st.ModTime().UTC()})
	}
	b, err := json.Marshal(out)
	return Result{Data: b}, err
}

// Walk bounded batches even for directories created before retention was enabled.
func walkEntries(dir *os.File, visit func(os.DirEntry) error) error {
	for {
		batch, err := dir.ReadDir(128)
		for _, e := range batch {
			if e2 := visit(e); e2 != nil {
				return e2
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

type entryHeap[T any] struct {
	items []T
	less  func(T, T) bool
}

func (h entryHeap[T]) Len() int           { return len(h.items) }
func (h entryHeap[T]) Less(i, j int) bool { return h.less(h.items[i], h.items[j]) }
func (h entryHeap[T]) Swap(i, j int)      { h.items[i], h.items[j] = h.items[j], h.items[i] }
func (h *entryHeap[T]) Push(v any)        { h.items = append(h.items, v.(T)) }
func (h *entryHeap[T]) Pop() any {
	n := len(h.items) - 1
	v := h.items[n]
	h.items = h.items[:n]
	return v
}

func firstPage(dir *os.File, allow func(os.DirEntry) bool) ([]os.DirEntry, error) {
	h := entryHeap[os.DirEntry]{less: func(a, b os.DirEntry) bool { return a.Name() > b.Name() }}
	err := walkEntries(dir, func(e os.DirEntry) error {
		if !allow(e) {
			return nil
		}
		if h.Len() < 257 {
			heap.Push(&h, e)
		} else if e.Name() < h.items[0].Name() {
			h.items[0] = e
			heap.Fix(&h, 0)
		}
		return nil
	})
	slices.SortFunc(h.items, func(a, b os.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
	return h.items, err
}

func trimLogs(dir *os.File, keep string) error {
	const maxCount = 1000
	const maxBytes = 32 << 20
	protected, err := os.Stat(filepath.Join(dir.Name(), keep))
	if err != nil {
		return err
	}
	total := protected.Size()
	h := entryHeap[os.FileInfo]{less: func(a, b os.FileInfo) bool {
		if a.ModTime().Equal(b.ModTime()) {
			return a.Name() < b.Name()
		}
		return a.ModTime().Before(b.ModTime())
	}}
	return walkEntries(dir, func(e os.DirEntry) error {
		key, ok := strings.CutSuffix(e.Name(), ".json")
		if e.Name() == keep || !ok || !id.Valid(key) {
			return nil
		}
		st, err := e.Info()
		if err != nil {
			return err
		}
		total += st.Size()
		heap.Push(&h, st)
		for h.Len() > 0 && (h.Len()+1 > maxCount || total > maxBytes) {
			old := heap.Pop(&h).(os.FileInfo)
			if err := os.Remove(filepath.Join(dir.Name(), old.Name())); err != nil {
				return err
			}
			total -= old.Size()
		}
		return nil
	})
}
