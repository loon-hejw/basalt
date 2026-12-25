// Package storage contains the common on-disk conventions used by the CLI.
package storage

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"
)

const DefaultRoot = "/var/lib/basalt"

func ContainerDir(root, id string) string { return filepath.Join(root, "containers", id) }

func SyncDir(dir string) error {
	parent, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer parent.Close()
	return parent.Sync()
}

func ReadJSON(path string, value any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, value)
}

func WriteJSON(path string, value any, dirMode, fileMode os.FileMode) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err = os.MkdirAll(dir, dirMode); err != nil {
		return err
	}
	var nonce [12]byte
	if _, err = rand.Read(nonce[:]); err != nil {
		return err
	}
	tmp := filepath.Join(dir, ".write-"+hex.EncodeToString(nonce[:]))
	if old, e := os.Lstat(path); e == nil {
		fileMode &= old.Mode().Perm()
	} else if !errors.Is(e, os.ErrNotExist) {
		return e
	}
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, fileMode)
	if err != nil {
		return err
	}
	defer os.Remove(tmp)
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	if err = os.Rename(tmp, path); err != nil {
		return err
	}
	return SyncDir(dir)
}

// Lock opens a stable sibling of the data being replaced. Closing it releases the flock.
func Lock(path string, shared bool, dirMode os.FileMode) (*os.File, error) {
	return LockContext(context.Background(), path, shared, dirMode, 0)
}

// LockContext acquires a flock, polling non-blockingly when ctx has a deadline or cancellation.
func LockContext(ctx context.Context, path string, shared bool, dirMode os.FileMode, extraFlags int) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), dirMode); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|extraFlags, 0600)
	if err != nil {
		return nil, err
	}
	mode := unix.LOCK_EX
	if shared {
		mode = unix.LOCK_SH
	}
	if ctx.Done() == nil {
		for {
			if err = unix.Flock(int(f.Fd()), mode); !errors.Is(err, unix.EINTR) {
				break
			}
		}
		if err != nil {
			f.Close()
			return nil, err
		}
		return f, nil
	}
	for {
		err = unix.Flock(int(f.Fd()), mode|unix.LOCK_NB)
		if err == nil {
			return f, nil
		}
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EAGAIN) {
			f.Close()
			return nil, err
		}
		select {
		case <-ctx.Done():
			f.Close()
			return nil, ctx.Err()
		case <-time.After(40 * time.Millisecond):
		}
	}
}
