package workspace

import (
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/hejw/basalt/internal/core/filetree"
)

const FilesFormat = "basalt-project-files-v1"

// Private components are local even inside nested packages.
func Private(name string) bool {
	switch path.Base(name) {
	case ".venv", "node_modules", ".git", "__pycache__":
		return true
	}
	return false
}

type entry struct {
	kind   string
	mode   fs.FileMode
	size   int64
	digest string
	link   string
}

type tree struct {
	dir   string
	files map[string]entry
}

func inspect(dir string) (tree, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return tree{}, err
	}
	defer root.Close()
	m, err := filetree.ScanManifest(root)
	if err != nil {
		return tree{}, err
	}
	t := tree{dir, make(map[string]entry, len(m))}
	for _, e := range m {
		if Private(e.Path) {
			return tree{}, fmt.Errorf("private dependency path in project revision: %s", e.Path)
		}
		t.files[e.Path] = entry{e.Kind, e.Mode, e.Size, e.Digest, e.Target}
	}
	return t, nil
}

type choice struct {
	entry
	source string
}

func merge(base, draft, head tree, resolve []string, keepLocal bool) (map[string]choice, []string) {
	names := map[string]entry{}
	for _, t := range []tree{base, draft, head} {
		maps.Copy(names, t.files)
	}
	out, conflicts := map[string]choice{}, map[string]bool{}
	for name := range names {
		b, l, h := base.files[name], draft.files[name], head.files[name]
		pick := head
		forced := slices.ContainsFunc(resolve, func(p string) bool { return p == name || strings.HasPrefix(name, p+"/") })
		switch {
		case forced:
			if keepLocal {
				pick = draft
			}
		case l == b || l == h:
		case h == b:
			pick = draft
		default:
			conflicts[name] = true
			continue
		}
		if e, ok := pick.files[name]; ok {
			out[name] = choice{e, filepath.Join(pick.dir, name)}
		}
	}
	for name := range out {
		if parent := path.Dir(name); parent != "." && out[parent].kind != "dir" {
			conflicts[parent] = true
		}
	}
	return out, slices.Sorted(maps.Keys(conflicts))
}

func sameView(selected map[string]choice, t tree) bool {
	if len(selected) != len(t.files) {
		return false
	}
	for p, e := range selected {
		if t.files[p] != e.entry {
			return false
		}
	}
	return true
}

func materialize(dir string, selected map[string]choice) error {
	if len(selected) > filetree.MaxArchiveEntries {
		return filetree.ErrArchiveLimit
	}
	left := filetree.DefaultArchiveBytes
	for _, item := range selected {
		if item.size > left {
			return filetree.ErrArchiveLimit
		}
		left -= item.size
	}
	names := slices.Sorted(maps.Keys(selected))
	for _, name := range names {
		item, target := selected[name], filepath.Join(dir, name)
		var err error
		switch item.kind {
		case "dir":
			err = os.Mkdir(target, 0700)
		case "link":
			err = os.Symlink(item.link, target)
		default:
			err = os.Link(item.source, target)
		}
		if err != nil {
			return err
		}
	}
	for _, name := range slices.Backward(names) {
		if e := selected[name]; e.kind == "dir" {
			if err := os.Chmod(filepath.Join(dir, name), e.mode); err != nil {
				return err
			}
		}
	}
	return nil
}
