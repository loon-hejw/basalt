package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/hejw/basalt/internal/cachemount"
	"github.com/hejw/basalt/internal/core/filetree"
	"github.com/hejw/basalt/internal/rpc"
	"golang.org/x/sys/unix"
)

const guestCacheBase = "/run/basalt-dependency-cache"

func mountCacheDisk(device, bytesStr, inodesStr string) error {
	if device != "vdb" && device != "vdc" {
		return errors.New("invalid cache disk assignment")
	}
	if err := os.MkdirAll(guestCacheBase, 0700); err != nil {
		return err
	}
	if err := unix.Mount("/dev/"+device, guestCacheBase, "ext4", unix.MS_NODEV|unix.MS_NOSUID|unix.MS_NOEXEC, ""); err != nil {
		return fmt.Errorf("mount dependency cache disk: %w", err)
	}
	var bytes, inodes uint64
	for _, pair := range []struct {
		s   string
		dst *uint64
	}{{bytesStr, &bytes}, {inodesStr, &inodes}} {
		if pair.s == "" {
			continue
		}
		n, err := strconv.ParseUint(pair.s, 10, 64)
		if err != nil {
			return err
		}
		*pair.dst = n
	}
	if err := cachemount.CheckCapacity(guestCacheBase, bytes, inodes); err != nil {
		return err
	}
	return os.Chmod(guestCacheBase, 0700)
}

func cacheHelper(op string) error {
	if os.Geteuid() != userID {
		return errors.New("expected sandbox identity")
	}
	if err := unix.Fchdir(3); err != nil {
		return err
	}
	if op == "export" {
		return filetree.PackLimited(os.Stdout, ".", cachemount.Format, nil, cachemount.MaxEntryBytes)
	}
	limit, err := strconv.ParseInt(op, 10, 64)
	if err != nil || limit <= 0 || limit > cachemount.MaxEntryBytes {
		return errors.New("invalid cache size")
	}
	return filetree.UnpackLimited(os.Stdin, ".", cachemount.Format, limit)
}

func (a *guestAgent) cacheTransfer(w http.ResponseWriter, r *http.Request) {
	lease, tool, ok := strings.Cut(strings.TrimPrefix(r.URL.Path, rpc.GuestCachePath), "/")
	if !ok || !(rpc.GuestCache{Lease: lease, Tool: tool}).Valid() {
		http.NotFound(w, r)
		return
	}
	var seq uint64
	if r.Method == http.MethodDelete || r.Method == http.MethodPut {
		var err error
		if seq, err = strconv.ParseUint(r.Header.Get(rpc.GuestCacheSeqHeader), 10, 64); err != nil || seq == 0 {
			http.Error(w, "invalid cache sequence", http.StatusBadRequest)
			return
		}
	}
	if r.Method == http.MethodDelete {
		a.Lock()
		defer a.Unlock()
	} else {
		a.RLock()
		defer a.RUnlock()
	}
	if a.closing {
		http.Error(w, "VM stopping", http.StatusServiceUnavailable)
		return
	}
	if r.Method == http.MethodPut && seq <= a.retiredSeq {
		http.Error(w, "cache checkout retired", http.StatusGone)
		return
	}
	var st unix.Statfs_t
	if err := unix.Statfs(guestCacheBase, &st); err != nil || st.Type != unix.EXT4_SUPER_MAGIC {
		http.Error(w, "dependency cache disk unavailable", http.StatusServiceUnavailable)
		return
	}
	parent := filepath.Join(guestCacheBase, lease)
	dest := filepath.Join(parent, tool)
	if r.Method == http.MethodDelete {
		a.retiredSeq = max(a.retiredSeq, seq)
		events, err := os.ReadFile(filepath.Join(a.cg, "policy-workloads", "cgroup.events"))
		if !errors.Is(err, os.ErrNotExist) && (err != nil || !strings.Contains(string(events), "populated 0\n")) {
			http.Error(w, "workloads have not drained", http.StatusConflict)
			return
		}
		if err := removeGuestCache(parent, dest); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodPut && r.Method != http.MethodGet {
		http.Error(w, "expected PUT, GET or DELETE", 405)
		return
	}
	committed, op := false, "export"
	if r.Method == http.MethodPut {
		op = r.Header.Get(rpc.StageLimitHeader)
		limit, err := strconv.ParseInt(op, 10, 64)
		if err != nil || limit <= 0 || limit > cachemount.MaxEntryBytes {
			http.Error(w, "invalid cache limit", 400)
			return
		}
		if err = r.Context().Err(); err != nil {
			http.Error(w, err.Error(), http.StatusRequestTimeout)
			return
		}
		if err = os.MkdirAll(parent, 0700); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if err = os.Mkdir(dest, 0700); err != nil {
			http.Error(w, errors.Join(err, removeEmptyLease(parent)).Error(), http.StatusConflict)
			return
		}
		defer func() {
			if !committed {
				if err := removeGuestCache(parent, dest); err != nil {
					slog.Warn("remove incomplete guest cache", "lease", lease, "tool", tool, "error", err)
				}
			}
		}()
		if err = os.Chown(dest, userID, userID); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, limit)
	}
	dir, err := os.Open(dest)
	if err != nil {
		http.Error(w, err.Error(), 404)
		return
	}
	defer dir.Close()
	cmd := userHelperCmd(r.Context(), "dependency-cache", op)
	cmd.ExtraFiles = []*os.File{dir}
	if r.Method == http.MethodPut {
		cmd.Stdin = r.Body
		if err = cmd.Run(); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		if err = r.Context().Err(); err != nil {
			http.Error(w, err.Error(), http.StatusRequestTimeout)
			return
		}
		committed = true
		w.WriteHeader(http.StatusNoContent)
		return
	}
	cmd.Stdout = w
	w.Header().Set("Content-Type", "application/gzip")
	if err = cmd.Run(); err != nil {
		panic(http.ErrAbortHandler)
	}
}

func removeGuestCache(parent, dest string) error {
	if err := filetree.RemoveTree(dest); err != nil {
		return err
	}
	return removeEmptyLease(parent)
}

func removeEmptyLease(parent string) error {
	if err := os.Remove(parent); !errors.Is(err, os.ErrNotExist) && !errors.Is(err, unix.ENOTEMPTY) {
		return err
	}
	return nil
}

func mountGuestCaches(root string, image bool, workspaceAt string) error {
	data := os.Getenv("BASALT_HELPER_CACHES")
	if data == "" {
		return nil
	}
	if workspaceAt == "/cache" || strings.HasPrefix(workspaceAt, "/cache/") {
		return errors.New("workspace overlaps dependency cache")
	}
	var caches []rpc.GuestCache
	if err := json.Unmarshal([]byte(data), &caches); err != nil {
		return err
	}
	for _, c := range caches {
		if !c.Valid() {
			return errors.New("invalid guest cache mount")
		}
		attr := uint64(unix.MOUNT_ATTR_NOSUID | unix.MOUNT_ATTR_NODEV | unix.MOUNT_ATTR_NOEXEC)
		if c.ReadOnly {
			attr |= unix.MOUNT_ATTR_RDONLY
		}
		if err := bindGuestDir(root, "/cache/"+c.Tool, guestCacheBase, c.Lease+"/"+c.Tool, !image, attr); err != nil {
			return err
		}
	}
	return nil
}

func bindGuestDir(root, target, base, source string, create bool, attrs uint64) error {
	const flags = unix.O_PATH | unix.O_NOFOLLOW | unix.O_DIRECTORY | unix.O_CLOEXEC
	dest, err := unix.Open(root, flags, 0)
	if err != nil {
		return err
	}
	defer func() { unix.Close(dest) }()
	for part := range strings.SplitSeq(strings.TrimPrefix(target, "/"), "/") {
		if part == "" || part == "." || part == ".." {
			return errors.New("invalid guest mount path")
		}
		next, e := unix.Openat(dest, part, flags, 0)
		if errors.Is(e, unix.ENOENT) && create {
			if e = unix.Mkdirat(dest, part, 0755); e != nil && !errors.Is(e, unix.EEXIST) {
				return e
			}
			next, e = unix.Openat(dest, part, flags, 0)
		}
		if e != nil {
			return e
		}
		unix.Close(dest)
		dest = next
	}
	parent, err := unix.Open(base, flags, 0)
	if err != nil {
		return err
	}
	defer unix.Close(parent)
	src, err := unix.Openat2(parent, source, &unix.OpenHow{Flags: flags, Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS})
	if err != nil {
		return err
	}
	defer unix.Close(src)
	tree, err := unix.OpenTree(src, "", unix.AT_EMPTY_PATH|unix.OPEN_TREE_CLONE|unix.OPEN_TREE_CLOEXEC)
	if err != nil {
		return err
	}
	defer unix.Close(tree)
	if attrs != 0 {
		if err = unix.MountSetattr(tree, "", unix.AT_EMPTY_PATH, &unix.MountAttr{Attr_set: attrs}); err != nil {
			return err
		}
	}
	return unix.MoveMount(tree, "", dest, "", unix.MOVE_MOUNT_F_EMPTY_PATH|unix.MOVE_MOUNT_T_EMPTY_PATH)
}
