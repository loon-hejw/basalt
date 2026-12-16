package cli

import (
	"errors"
	"io"
	"path/filepath"
	"testing"

	"github.com/hejw/basalt/internal/runtime"
)

func TestMacCommandsRequireLinuxBeforeUsingHostState(t *testing.T) {
	rootCmd := NewRootCommand(t.TempDir())
	for _, args := range [][]string{{"run"}, {"volume", "ls"}, {"pipeline", "run", "missing.yaml"}} {
		rootCmd.SetArgs(args)
		if err := rootCmd.Execute(); !errors.Is(err, runtime.ErrRequiresLinux) {
			t.Errorf("%v returned %v, want the Linux host error", args, err)
		}
	}
}

func TestMacLocalCommands(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	store, err := openImageStore("")
	if err != nil || store.Root != filepath.Join(home, "Library", "Application Support", "basalt") {
		t.Fatalf("macOS image store: %v, %v", store, err)
	}
	for _, args := range [][]string{{"images"}, {"image", "prune"}, {"sandbox", "--help"}, {"server", "--help"}, {"worker", "--help"}, {"__completeNoDesc", "run", "--net"}} {
		cmd := NewRootCommand("")
		cmd.SetArgs(args)
		cmd.SetOut(io.Discard)
		cmd.SetErr(io.Discard)
		if err := cmd.Execute(); err != nil {
			t.Errorf("%v: %v", args, err)
		}
	}
}
