// Package microvm owns VM lifecycle and remote disks on a trusted Linux node.
package microvm

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	taskid "github.com/hejw/basalt/internal/core/id"
	"github.com/hejw/basalt/internal/core/process"
	"github.com/hejw/basalt/internal/core/taskstate"
	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/workspace"
)

func digest(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err = io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func (c Config) runTool(name string, args ...string) error {
	if b, err := process.BundledCommand(context.Background(), c.HostTools, name, args...).CombinedOutput(); err != nil {
		return fmt.Errorf("%s: %w: %s", name, err, strings.TrimSpace(string(b)))
	}
	return nil
}

func (c Config) Create(profile string, cpus, mem, disk int) (Task, error) {
	return c.CreateWorkspace(profile, cpus, mem, disk, nil)
}

func (c Config) CreateWorkspace(profile string, cpus, mem, disk int, ref *workspace.Ref) (Task, error) {
	id, err := taskid.New()
	if err != nil {
		return Task{}, err
	}
	return c.createDisk(id, profile, cpus, mem, disk, ref, false, nil, "")
}

// CreateAssigned uses the ID already reserved by the control service.
func (c Config) CreateAssigned(id, profile string, cpus, mem, disk int, ref *workspace.Ref) (Task, error) {
	if !taskid.Valid(id) {
		return Task{}, errors.New("invalid assigned ID")
	}
	return c.createDisk(id, profile, cpus, mem, disk, ref, true, nil, "")
}

// Inspect distinguishes a missing disk from an inaccessible mount or damaged manifest.
func (c Config) Inspect(profile, id string) (*Task, error) {
	if !taskid.Valid(id) {
		return nil, errors.New("invalid task ID")
	}
	s, err := c.Open(profile)
	if err != nil {
		return nil, err
	}
	defer s.Close()
	if _, err = os.Stat(s.task(id)); os.IsNotExist(err) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	t, err := s.load(id)
	return &t, err
}

func (c Config) KernelDigest() (string, error) { return digest(c.Kernel) }

func (c Config) createDisk(id, profile string, cpus, mem, disk int, ref *workspace.Ref, managed bool, spec *driver.Spec, drive string) (Task, error) {
	var t Task
	if cpus < 1 || cpus > 32 || mem < 256 || mem > 131072 || disk < 1 || disk > 1024 {
		return t, errors.New("invalid VM quota (CPU 1..32, memory 256..131072 MiB, disk 1..1024 GiB)")
	}
	s, err := c.Open(profile)
	if err != nil {
		return t, err
	}
	defer s.Close()
	info, err := os.Stat(c.Template)
	if err != nil {
		return t, err
	}
	if !info.Mode().IsRegular() || info.Size() > int64(disk)<<30 {
		return t, errors.New("template does not fit in the requested disk")
	}
	hash, err := digest(c.Kernel)
	if err != nil {
		return t, err
	}
	t = Task{
		ID: id, Spec: spec, ClusterManaged: managed, Storage: profile, Arch: runtime.GOARCH,
		TemplateVersion: c.TemplateVersion, GuestInit: c.GuestInit, KernelSHA: hash,
		CPUs: cpus, Memory: mem, Disk: disk, State: taskstate.Stopped, Created: time.Now().UTC(),
	}
	if ref != nil {
		t.Workspace = ref
		if !managed {
			t.Operator, err = OperatorUID()
			if err != nil {
				return t, err
			}
		}
	}
	tmp, err := os.MkdirTemp(s.path, ".creating-")
	if err != nil {
		return t, err
	}
	defer os.RemoveAll(tmp)
	dest := filepath.Join(tmp, "root.ext4")
	if err = c.runTool("cp", "--sparse=always", "--reflink=auto", "--", c.Template, dest); err != nil {
		return t, err
	}
	// Share only the disk inode with the reserved VMM group. Root-squashed
	// exports can provide this GID through anongid or a setgid directory.
	info, err = os.Stat(dest)
	if err != nil {
		return t, err
	}
	if info.Sys().(*syscall.Stat_t).Gid != vmmUID {
		if err = os.Chown(dest, -1, vmmUID); err != nil {
			return t, fmt.Errorf("grant disk access to VMM group %d: %w", vmmUID, err)
		}
	}
	if err = os.Chmod(dest, 0660); err != nil {
		return t, err
	}
	if err = os.Truncate(dest, int64(disk)<<30); err != nil {
		return t, err
	}
	// resize2fs only sees a fresh copy of the operator's trusted template.
	if err = c.runTool("resize2fs", "-f", dest); err != nil {
		return t, err
	}
	if err = syncPath(dest); err != nil {
		return t, err
	}
	if drive != "" {
		t.ImageKey = filepath.Base(drive)
		target := filepath.Join(tmp, "image.ext4")
		if err = c.runTool("cp", "--sparse=always", "--reflink=auto", "--", drive, target); err != nil {
			return t, err
		}
		info, e := os.Stat(target)
		if e != nil {
			return t, e
		}
		if info.Sys().(*syscall.Stat_t).Gid != vmmUID {
			if err = os.Chown(target, -1, vmmUID); err != nil {
				return t, err
			}
		}
		if err = os.Chmod(target, 0440); err != nil {
			return t, err
		}
		if err = syncPath(target); err != nil {
			return t, err
		}
	}
	if err = os.WriteFile(filepath.Join(tmp, "writer.lock"), nil, 0600); err != nil {
		return t, err
	}
	if err = save(tmp, t); err != nil {
		return t, err
	}
	if err = os.Rename(tmp, s.task(t.ID)); err != nil {
		return t, err
	}
	return t, s.dir.Sync()
}
