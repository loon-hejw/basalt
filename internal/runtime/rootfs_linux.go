package runtime

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/hejw/basalt/internal/core/storage"
	"github.com/hejw/basalt/internal/image"
	"github.com/hejw/basalt/internal/state"
)

type containerImageRoot struct {
	Root        string              `json:"image_root,omitempty"`
	Layers      []string            `json:"image_layers,omitempty"`
	PrivateTree bool                `json:"private_tree,omitempty"`
	Manifest    image.ImageManifest `json:"image_manifest,omitempty"`
}

// prepareRootfs pins the exact image selected on first start. A stopped
// container can remount its existing upper even after its tag is removed.
func prepareRootfs(store *image.Store, imageRef, containerID string, uid, gid int) (string, image.ImageManifest, func() error, error) {
	var pin containerImageRoot
	lock, err := store.LockLayers(true)
	if err != nil {
		return "", pin.Manifest, nil, err
	}
	defer lock.Close()
	cdir := storage.ContainerDir(store.Root, containerID)
	owner := filepath.Join(cdir, "image-root.json")
	err = storage.ReadJSON(owner, &pin)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", pin.Manifest, nil, err
	}
	if len(pin.Manifest.Layers) == 0 && pin.Root != "" {
		// Legacy pins record only their materialized lower. The state that
		// launched that lower keeps its resolved configuration even if the
		// tag has since been replaced or removed.
		prior, err := state.NewStore(store.Root).Load(containerID)
		if err != nil {
			return "", pin.Manifest, nil, err
		}
		pin.Manifest.Env, pin.Manifest.WorkingDir, pin.Manifest.Cmd = prior.ImageEnv, prior.WorkingDir, prior.Cmd
	} else if len(pin.Manifest.Layers) == 0 {
		ref, err := image.ParseReference(imageRef)
		if err != nil {
			return "", pin.Manifest, nil, err
		}
		pin.Manifest, err = store.Lookup(ref)
		if err != nil {
			return "", pin.Manifest, nil, fmt.Errorf("image %q: %w", imageRef, err)
		}
	}
	upper, work, merged := filepath.Join(cdir, "upper"), filepath.Join(cdir, "work"), filepath.Join(cdir, "merged")
	for _, dir := range []string{upper, work, merged} {
		if err = os.MkdirAll(dir, 0755); err != nil {
			return "", pin.Manifest, nil, err
		}
	}
	if uid > 0 {
		if err = os.Chown(upper, uid, gid); err != nil {
			return "", pin.Manifest, nil, err
		}
	}
	if err = pin.mount(store, upper, work, merged, uid, gid); err != nil {
		return "", pin.Manifest, nil, err
	}
	cleanup := func() error {
		if pin.PrivateTree {
			return nil
		}
		return image.UnmountOverlay(merged)
	}
	err = storage.WriteJSON(owner, &pin, 0755, 0600)
	if err == nil {
		err = store.BindRoot(owner)
	}
	if err != nil {
		return "", pin.Manifest, nil, errors.Join(err, cleanup())
	}
	return merged, pin.Manifest, cleanup, nil
}

func (p *containerImageRoot) mount(store *image.Store, upper, work, merged string, uid, gid int) error {
	if rootlessService() {
		return p.mountRootless(store, upper, work, merged, uid, gid)
	}
	if p.Root != "" {
		return image.MountOverlay([]string{p.Root}, upper, work, merged)
	}
	ctx := context.Background()
	view, err := store.View(ctx, p.Manifest)
	if err != nil {
		return err
	}
	lowers, err := store.NativeLowers(view, uid > 0)
	if err != nil {
		return err
	}
	if len(lowers) != 0 {
		var ns *os.File
		if uid > 0 {
			ns, err = volumeUserNS(serviceIDs{uid, gid}, serviceIDs{})
			if ns != nil {
				defer ns.Close()
			}
		}
		if err == nil {
			err = image.MountLowers(lowers, upper, work, merged, ns, false)
		}
		if err == nil {
			p.Layers = lowers
			return nil
		}
		if !image.UnsupportedOverlay(err) {
			return err
		}
	}
	if uid > 0 {
		p.Root, err = store.MaterializeServiceRoot(ctx, view, uid, gid)
	} else {
		p.Root, err = store.MaterializeRoot(ctx, view)
	}
	if err != nil {
		return err
	}
	p.Layers = nil
	return image.MountOverlay([]string{p.Root}, upper, work, merged)
}

func (p *containerImageRoot) mountRootless(store *image.Store, upper, work, merged string, uid, gid int) error {
	if p.PrivateTree {
		return nil
	}
	ctx := context.Background()
	view, err := store.View(ctx, p.Manifest)
	if err != nil {
		return err
	}
	if p.Root == "" && uid == 0 {
		ls, e := store.NativeLowers(view, false)
		if e != nil {
			return e
		}
		if len(ls) > 0 {
			if e = image.MountLowers(ls, upper, work, merged, nil, true); e == nil {
				p.Layers = ls
				return nil
			} else if !image.UnsupportedOverlay(e) {
				return e
			}
		}
	}
	if p.Root == "" {
		if uid == 0 {
			p.Root, err = store.MaterializeSingleID(ctx, view)
		} else {
			p.Root, err = store.MaterializeServiceRoot(ctx, view, uid, gid)
		}
		if err != nil {
			return err
		}
	}
	if err = image.MountLowers([]string{p.Root}, upper, work, merged, nil, true); err == nil {
		return nil
	} else if !image.UnsupportedOverlay(err) {
		return err
	}
	// The published private tree persists writes across starts on filesystems
	// where the kernel cannot mount userxattr OverlayFS.
	children, err := os.ReadDir(upper)
	if err != nil {
		return err
	}
	if len(children) > 0 {
		return errors.New("cannot switch an existing writable overlay to a materialized root")
	}
	if data, e := exec.Command("cp", "-a", "--reflink=auto", "--", p.Root+"/.", merged).CombinedOutput(); e != nil {
		return fmt.Errorf("materialize rootless image: %w: %s", e, data)
	}
	p.PrivateTree = true
	p.Layers = nil
	return nil
}
