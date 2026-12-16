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
	mode   fs.FileMode
	size   int64
	digest [32]byte
	link   string
}

type tree struct {
	dir   string
	files map[string]entry
}

func inspect(dir string) (tree, error) {
	t := tree{dir, make(map[string]entry)}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return t, err
	}
	defer root.Close()
	err = fs.WalkDir(root.FS(), ".", func(name string, item fs.DirEntry, err error) error {
		if err != nil || name == "." {
			return err
		}
		if Private(name) {
			return fmt.Errorf("private dependency path in project revision: %s", name)
		}
		st, err := item.Info()
		if err != nil {
			return err
		}
		e := entry{mode: st.Mode().Type() | st.Mode().Perm()}
		switch {
		case st.IsDir():
		case st.Mode()&fs.ModeSymlink != 0:
			e.link, err = root.Readlink(name)
		case st.Mode().IsRegular():
			e.digest, e.size, err = filetree.HashRegular(root, name)
		default:
			return fmt.Errorf("unsupported project file: %s", name)
		}
		t.files[name] = e
		return err
	})
	return t, err
}

type choice struct {
	entry
	source string
}

// A missing map entry is a deletion. A zero-permission empty regular file
// still has a nonzero content digest and cannot compare equal to a deletion.
func merge(base, draft, head tree, resolve []string, keepLocal bool) (map[string]choice, []string) {
	names := map[string]entry{}
	for _, t := range []tree{base, draft, head} {
		maps.Copy(names, t.files)
	}
	out := map[string]choice{}
	conflicts := map[string]bool{}
	for name := range names {
		b, l, h := base.files[name], draft.files[name], head.files[name]
		pick := head
		forced := false
		for _, p := range resolve {
			if p == name || strings.HasPrefix(name, p+"/") {
				forced = true
				break
			}
		}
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
	// A deletion or file/directory replacement also conflicts with a new child
	// on the other side, even though they are different map keys.
	for name := range out {
		if parent := path.Dir(name); parent != "." && !out[parent].mode.IsDir() {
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
		item := selected[name]
		target := filepath.Join(dir, name)
		var err error
		switch {
		case item.mode.IsDir():
			err = os.Mkdir(target, 0700)
		case item.mode&fs.ModeSymlink != 0:
			err = os.Symlink(item.link, target)
		default:
			err = os.Link(item.source, target)
		}
		if err != nil {
			return err
		}
	}
	for _, name := range slices.Backward(names) {
		if e := selected[name]; e.mode.IsDir() {
			if err := os.Chmod(filepath.Join(dir, name), e.mode.Perm()); err != nil {
				return err
			}
		}
	}
	return nil
}
