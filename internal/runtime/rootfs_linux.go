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

func prepareRootfs(store *image.Store, imageRef, containerID string, uid, gid int) (string, image.ImageManifest, func() error, error) {
	var pin containerImageRoot
	lock, err := store.LockLayers(true)
	if err != nil {
		return "", pin.Manifest, nil, err
	}
	defer lock.Close()
	cdir := storage.ContainerDir(store.Root, containerID)
	owner := filepath.Join(cdir, "image-root.json")
	if err = storage.ReadJSON(owner, &pin); err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", pin.Manifest, nil, err
	}
	if len(pin.Manifest.Layers) == 0 && pin.Root != "" {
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
		if pin.Manifest, err = store.Lookup(ref); err != nil {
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
	if err = storage.WriteJSON(owner, &pin, 0755, 0600); err == nil {
		err = store.BindRoot(owner)
	}
	if err != nil {
		return "", pin.Manifest, nil, errors.Join(err, cleanup())
	}
	return merged, pin.Manifest, cleanup, nil
}

func (p *containerImageRoot) mount(store *image.Store, upper, work, merged string, uid, gid int) error {
	rootless := rootlessService()
	if rootless && p.PrivateTree {
		return nil
	}
	if !rootless && p.Root != "" {
		return image.MountOverlay([]string{p.Root}, upper, work, merged)
	}
	ctx := context.Background()
	view, err := store.View(ctx, p.Manifest)
	if err != nil {
		return err
	}
	if p.Root == "" && (!rootless || uid == 0) {
		lowers, err := store.NativeLowers(view, !rootless && uid > 0)
		if err != nil {
			return err
		}
		if len(lowers) > 0 {
			var ns *os.File
			if !rootless && uid > 0 {
				if ns, err = volumeUserNS(serviceIDs{uid, gid}, serviceIDs{}); ns != nil {
					defer ns.Close()
				}
			}
			if err == nil {
				err = image.MountLowers(lowers, upper, work, merged, ns, rootless)
			}
			if err == nil {
				p.Layers = lowers
				return nil
			}
			if !image.UnsupportedOverlay(err) {
				return err
			}
		}
	}
	if p.Root == "" {
		switch {
		case uid > 0:
			p.Root, err = store.MaterializeServiceRoot(ctx, view, uid, gid)
		case rootless:
			p.Root, err = store.MaterializeSingleID(ctx, view)
		default:
			p.Root, err = store.MaterializeRoot(ctx, view)
		}
		if err != nil {
			return err
		}
	}
	if !rootless {
		p.Layers = nil
		return image.MountOverlay([]string{p.Root}, upper, work, merged)
	}
	if err = image.MountLowers([]string{p.Root}, upper, work, merged, nil, true); err == nil {
		return nil
	} else if !image.UnsupportedOverlay(err) {
		return err
	}
	if children, err := os.ReadDir(upper); err != nil {
		return err
	} else if len(children) > 0 {
		return errors.New("cannot switch an existing writable overlay to a materialized root")
	}
	if data, e := exec.Command("cp", "-a", "--reflink=auto", "--", p.Root+"/.", merged).CombinedOutput(); e != nil {
		return fmt.Errorf("materialize rootless image: %w: %s", e, data)
	}
	p.PrivateTree, p.Layers = true, nil
	return nil
}
