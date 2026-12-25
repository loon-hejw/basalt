package isolation

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestMountPointRequiresPhysicalDirectory(t *testing.T) {
	root := t.TempDir()
	if target, err := mountPoint(root, "/workspace/input", true); err != nil || target != filepath.Join(root, "workspace/input") {
		t.Fatal(target, err)
	}
	must(t, os.Symlink("workspace", filepath.Join(root, "alias")))
	for _, p := range []string{"/alias", "/alias/input", "/", "relative"} {
		if _, err := mountPoint(root, p, true); err == nil {
			t.Errorf("unexpected mount destination %q", p)
		}
	}
}

func TestJobWorkspacePublishesSanitizedGeneration(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("rootful jobs only")
	}
	parent, taskDir := t.TempDir(), t.TempDir()
	must(t, errors.Join(os.Chmod(parent, 0700), os.Chmod(taskDir, 0700)))
	src := filepath.Join(parent, "workspace")
	must(t, os.Mkdir(src, 0700))
	original, outside := filepath.Join(src, "input"), filepath.Join(parent, "original")
	must(t, errors.Join(os.WriteFile(original, []byte("old"), 0600), os.Link(original, outside)))
	job := func(ctx context.Context, path string, run func(string) error) error {
		return WithJobWorkspace(ctx, path, taskDir, func(dir string) (bool, error) { return true, run(dir) })
	}
	must(t, job(t.Context(), src, func(dir string) error {
		in := filepath.Join(dir, "input")
		if err := errors.Join(
			os.WriteFile(in, []byte("updated"), 0600),
			os.Link(in, filepath.Join(dir, "link")),
			os.Chmod(in, os.ModeSetuid|os.ModeSetgid|0640),
			os.Chmod(dir, os.ModeSetgid|0750),
			os.WriteFile(filepath.Join(dir, "script"), nil, 0750),
			os.Symlink("input", filepath.Join(dir, "sym")),
		); err != nil {
			return err
		}
		if data, err := os.ReadFile(original); err != nil || string(data) != "old" {
			t.Fatal("published workspace changed during run", err)
		}
		return nil
	}))
	in, err := os.Stat(original)
	must(t, err)
	link, err := os.Stat(filepath.Join(src, "link"))
	must(t, err)
	if !os.SameFile(in, link) || in.Mode() != 0640 {
		t.Fatalf("published link or mode: %s", in.Mode())
	}
	if info, err := os.Stat(src); err != nil || info.Mode() != os.ModeDir|0750 {
		t.Fatalf("published directory: %v, %v", info, err)
	}
	if script, err := os.Stat(filepath.Join(src, "script")); err != nil || script.Mode() != 0750 {
		t.Fatalf("ordinary executable: %v, %v", script, err)
	}
	if s, err := os.Readlink(filepath.Join(src, "sym")); err != nil || s != "input" {
		t.Fatal(s, err)
	}
	if b, err := os.ReadFile(outside); err != nil || string(b) != "old" {
		t.Fatal("changed external hard link", err)
	}
	for _, fail := range []string{"cancel", "error", "special-file"} {
		ctx, cancel := context.WithCancel(t.Context())
		err := job(ctx, src, func(dir string) error {
			if err := os.Remove(filepath.Join(dir, "input")); err != nil {
				return err
			}
			switch fail {
			case "cancel":
				cancel()
				return nil
			case "error":
				return errors.New("setup failed")
			default:
				return unix.Mkfifo(filepath.Join(dir, "fifo"), 0600)
			}
		})
		cancel()
		if err == nil {
			t.Fatalf("%s published incomplete results", fail)
		}
		if b, err := os.ReadFile(original); err != nil || string(b) != "updated" {
			t.Fatal("lost previous generation", err)
		}
	}
	must(t, WithJobWorkspace(t.Context(), src, taskDir, func(dir string) (bool, error) {
		return false, os.WriteFile(filepath.Join(dir, "input"), []byte("timed out"), 0600)
	}))
	if data, err := os.ReadFile(original); err != nil || string(data) != "updated" {
		t.Fatal("timeout published a partial workspace", err)
	}
	alias := filepath.Join(parent, "alias")
	must(t, os.Symlink(src, alias))
	mustReject := func(dir string) {
		t.Helper()
		if err := job(t.Context(), dir, func(string) error { t.Fatal("ran with unsafe workspace"); return nil }); err == nil {
			t.Fatal("accepted", dir)
		}
	}
	mustReject(alias)
	must(t, os.Chmod(parent, 0755))
	mustReject(src)
}

func TestJobWorkspacePinsTaskDirectory(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("rootful jobs only")
	}
	parent := t.TempDir()
	must(t, os.Chmod(parent, 0700))
	src, task, public, foreign := filepath.Join(parent, "work"), filepath.Join(parent, "work-tasks"), filepath.Join(parent, "public"), filepath.Join(parent, "foreign")
	nested := filepath.Join(src, "inner")
	for _, dir := range []string{src, task, nested, public, foreign} {
		must(t, os.Mkdir(dir, 0700))
	}
	must(t, errors.Join(os.Chmod(public, 0755), os.Chown(foreign, 65534, 65534)))
	alias := filepath.Join(parent, "alias")
	must(t, os.Symlink(src, alias))
	for _, dir := range []string{src, nested, alias, filepath.Join(alias, "inner"), public, foreign} {
		if err := WithJobWorkspace(t.Context(), src, dir, func(string) (bool, error) {
			t.Fatalf("ran with unsafe task directory %s", dir)
			return false, nil
		}); err == nil {
			t.Fatalf("accepted task directory %s", dir)
		}
	}
	moved := filepath.Join(parent, "moved")
	must(t, WithJobWorkspace(t.Context(), src, task, func(work string) (bool, error) {
		if filepath.Dir(filepath.Dir(work)) != task {
			t.Fatalf("expected a physical path under %s, got %s", task, work)
		}
		return true, errors.Join(os.WriteFile(filepath.Join(work, "output"), []byte("done"), 0600), os.Rename(task, moved))
	}))
	if data, err := os.ReadFile(filepath.Join(src, "output")); err != nil || string(data) != "done" {
		t.Fatal("lost published output", err)
	}
	if entries, err := os.ReadDir(moved); err != nil || len(entries) != 0 {
		t.Fatal("left scratch in the pinned directory", entries, err)
	}
}
