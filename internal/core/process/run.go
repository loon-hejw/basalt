package process

import (
	"bytes"
	"cmp"
	"context"
	"debug/elf"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const MaxOutput = 64 << 10

type Capture struct {
	buf       bytes.Buffer
	limit     int
	stream    io.Writer
	Truncated bool
}

func (s *Capture) Write(p []byte) (int, error) {
	n := len(p)
	if room := cmp.Or(s.limit, MaxOutput) - s.buf.Len(); n > room {
		p, s.Truncated = p[:room], true
	}
	if s.stream != nil && len(p) > 0 {
		if _, err := s.stream.Write(p); err != nil {
			return 0, err
		}
	}
	_, _ = s.buf.Write(p)
	return n, nil
}

func (s *Capture) String() string { return s.buf.String() }

func AppendImageEnv(env, imageEnv []string) []string {
	for _, entry := range imageEnv {
		if key, _, ok := strings.Cut(entry, "="); ok && key != "" {
			env = append(env, entry)
		}
	}
	return env
}

func ExitCode(st *os.ProcessState) (int, syscall.Signal) {
	if status, ok := st.Sys().(syscall.WaitStatus); ok && status.Signaled() {
		sig := status.Signal()
		return 128 + int(sig), sig
	}
	return st.ExitCode(), 0
}

func CheckStaticELF(f *os.File) error {
	bin, err := elf.NewFile(f)
	if err != nil {
		return fmt.Errorf("inspect static binary: %w", err)
	}
	for _, prog := range bin.Progs {
		if prog.Type == elf.PT_INTERP {
			return errors.New("binary must be statically linked")
		}
	}
	return nil
}

type Result struct {
	ExitCode  int
	Stdout    string
	Stderr    string
	Truncated bool
	TimedOut  bool
}

func WithTimeout(ctx context.Context, seconds int) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, time.Duration(cmp.Or(seconds, 120))*time.Second)
}

func Run(ctx context.Context, cmd *exec.Cmd) (Result, error) { return RunLimited(ctx, cmd, 0) }
func RunLimited(ctx context.Context, cmd *exec.Cmd, limit int) (Result, error) {
	return run(ctx, cmd, limit, false)
}
func RunGroup(ctx context.Context, cmd *exec.Cmd, limit int) (Result, error) {
	return run(ctx, cmd, limit, true)
}

func run(ctx context.Context, cmd *exec.Cmd, limit int, group bool) (Result, error) {
	cmd.WaitDelay = 500 * time.Millisecond
	var stdout, stderr Capture
	wire := func(dst *io.Writer, cap *Capture) {
		if limit > 0 {
			cap.limit, cap.stream, *dst = limit, *dst, cap
		} else if *dst == nil {
			*dst = cap
		} else {
			*dst = io.MultiWriter(*dst, cap)
		}
	}
	wire(&cmd.Stdout, &stdout)
	wire(&cmd.Stderr, &stderr)
	var err error
	if group {
		var mu sync.Mutex
		retired := false
		kill := func() error {
			if err := killProcessGroup(cmd.Process.Pid); !errors.Is(err, unix.ESRCH) {
				return err
			}
			return nil
		}
		cmd.Cancel = func() error {
			mu.Lock()
			defer mu.Unlock()
			if retired {
				return nil
			}
			return kill()
		}
		if err = cmd.Start(); err != nil {
			return Result{}, err
		}
		if err = WaitExited(cmd.Process.Pid); err != nil {
			err = fmt.Errorf("observe process group leader: %w", err)
		}
		mu.Lock()
		var cleanup error
		if err == nil {
			if cleanup = kill(); cleanup != nil {
				cleanup = fmt.Errorf("retire process group: %w", cleanup)
			}
		}
		retired = true
		mu.Unlock()
		wait := cmd.Wait()
		if err = errors.Join(err, cleanup); err != nil {
			return Result{}, err
		}
		err = wait
	} else {
		err = cmd.Run()
	}
	if cmd.ProcessState == nil {
		return Result{}, err
	}
	code, _ := ExitCode(cmd.ProcessState)
	return Result{
		ExitCode: code, Stdout: stdout.String(), Stderr: stderr.String(),
		Truncated: stdout.Truncated || stderr.Truncated, TimedOut: errors.Is(ctx.Err(), context.DeadlineExceeded),
	}, nil
}
