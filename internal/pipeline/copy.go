package pipeline

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
)

func copyTree(src, dst string) error {
	src, err := filepath.Abs(src)
	if err != nil {
		return err
	}
	if src, err = filepath.EvalSymlinks(src); err != nil {
		return fmt.Errorf("stat context %s: %w", src, err)
	}
	info, err := os.Stat(src)
	if err != nil {
		return fmt.Errorf("stat context %s: %w", src, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("context %s is not a directory", src)
	}
	root, err := os.OpenRoot(src)
	if err != nil {
		return err
	}
	defer root.Close()
	return filepath.WalkDir(src, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0755)
		}
		if d.Type()&os.ModeSymlink != 0 {
			resolved, err := filepath.EvalSymlinks(p)
			if os.IsNotExist(err) {
				return nil
			}
			if err != nil {
				return err
			}
			if rel, err = filepath.Rel(src, resolved); err != nil {
				return err
			}
			if !filepath.IsLocal(rel) {
				return fmt.Errorf("context link %q points outside the context", p)
			}
			if st, err := os.Stat(resolved); err != nil {
				return err
			} else if !st.Mode().IsRegular() {
				return nil
			}
		} else if !d.Type().IsRegular() {
			return nil
		}
		return copyFile(root, rel, target)
	})
}

func copyFile(root *os.Root, rel, dst string) error {
	in, err := root.Open(rel)
	if err != nil {
		return fmt.Errorf("open context file %q: %w", rel, err)
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("expected regular context file %q", rel)
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, info.Mode().Perm())
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
