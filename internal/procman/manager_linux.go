package procman

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/hejw/basalt/internal/core/id"
	"github.com/hejw/basalt/internal/core/process"
	"golang.org/x/sys/unix"
)

const DefaultWindow = 4 << 20
const maxSessionOutput = 16 << 20

type Manager struct {
	mu              sync.Mutex
	processes       []*child
	closed          bool
	outputAllocated int
	work            sync.WaitGroup
}

type child struct {
	owner *Manager
	Info
	mu              sync.Mutex
	inputMu         sync.Mutex
	out             output
	cmd             *exec.Cmd
	in              *os.File
	reaped          bool
	ready, finished chan struct{}
}

type writer struct {
	p       *child
	channel byte
}

func (w writer) Write(b []byte) (int, error) {
	m, p := w.p.owner, w.p
	m.mu.Lock()
	defer m.mu.Unlock()
	p.mu.Lock()
	before := len(p.out.bytes)
	p.out.append(w.channel, b)
	m.outputAllocated += len(p.out.bytes) - before
	p.mu.Unlock()
	// Evict older replays only when real output storage reaches the session
	// budget. Quiet handles do not reduce another process's replay window.
	for _, old := range m.processes {
		if m.outputAllocated <= maxSessionOutput {
			break
		}
		if old == p {
			continue
		}
		old.mu.Lock()
		m.outputAllocated -= len(old.out.bytes)
		old.out.discard()
		old.mu.Unlock()
	}
	return len(b), nil
}

// Start waits for RunAsInit to confirm that the actual user command has started.
// The manager owns cleanup on every path, including setup failures.
func (m *Manager) Start(cmd *exec.Cmd, tty bool, rows, cols uint16, limit, timeout int, cleanup func(int) error) (Info, error) {
	started := false
	defer func() {
		if !started && cleanup != nil {
			_ = cleanup(1)
		}
	}()
	m.mu.Lock()
	locked := true
	defer func() {
		if locked {
			m.mu.Unlock()
		}
	}()
	if m.closed {
		return Info{}, errors.New("session is stopping")
	}
	if len(m.processes) >= MaxHandles {
		var evict int
		for evict = 0; evict < len(m.processes); evict++ {
			p := m.processes[evict]
			if p.info().State == "exited" {
				break
			}
		}
		if evict == len(m.processes) {
			return Info{}, ErrCapacity
		}
		old := m.processes[evict]
		old.mu.Lock()
		m.outputAllocated -= len(old.out.bytes)
		old.out.discard()
		old.mu.Unlock()
		m.processes = append(m.processes[:evict], m.processes[evict+1:]...)
	}
	key, err := id.New()
	if err != nil {
		return Info{}, err
	}
	p := &child{owner: m, ready: make(chan struct{}), finished: make(chan struct{}), Info: Info{ID: key, State: "running", PTY: tty}, out: output{window: DefaultWindow, limit: limit}, cmd: cmd}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	var childInput *os.File
	if tty {
		p.in, childInput, err = OpenPTY(rows, cols)
		if err != nil {
			return Info{}, err
		}
		cmd.SysProcAttr.Setsid = true
		cmd.SysProcAttr.Setctty = true
		cmd.SysProcAttr.Ctty = 0
		cmd.Stdin, cmd.Stdout, cmd.Stderr = childInput, childInput, childInput
	} else {
		childInput, p.in, err = os.Pipe()
		if err != nil {
			return Info{}, err
		}
		cmd.SysProcAttr.Setpgid = true
		cmd.Stdin, cmd.Stdout, cmd.Stderr = childInput, writer{p, 0}, writer{p, 1}
	}
	defer childInput.Close()
	ack, writeReady, err := os.Pipe()
	if err != nil {
		p.in.Close()
		return Info{}, err
	}
	defer ack.Close()
	defer writeReady.Close()
	cmd.Env = append(cmd.Env, "BASALT_PROCESS_READY_FD="+strconv.Itoa(3+len(cmd.ExtraFiles)))
	cmd.ExtraFiles = append(cmd.ExtraFiles, writeReady)
	cmd.WaitDelay = 500 * time.Millisecond
	if err = cmd.Start(); err != nil {
		p.in.Close()
		return Info{}, err
	}
	started = true
	writeReady.Close()
	var copied chan struct{}
	if tty {
		copied = make(chan struct{})
		go func() { defer close(copied); _, _ = io.Copy(writer{p, 2}, p.in) }()
	}
	var timer *time.Timer
	if timeout > 0 {
		timer = time.AfterFunc(time.Duration(timeout)*time.Second, func() { _ = p.signal(unix.SIGKILL) })
	}
	m.processes = append(m.processes, p)
	m.work.Go(func() {
		defer close(p.finished)
		if timer != nil {
			defer timer.Stop()
		}
		// A zombie leader reserves its pid and process group until Wait.
		err := process.WaitExited(cmd.Process.Pid)
		p.mu.Lock()
		if err == nil {
			_ = unix.Kill(-cmd.Process.Pid, unix.SIGKILL)
		}
		p.reaped = true
		p.mu.Unlock()
		_ = cmd.Wait()
		var cleanupErr error
		if cleanup != nil {
			cleanupErr = cleanup(cmd.ProcessState.ExitCode())
		}
		if copied != nil {
			// A daemon could have left the group while retaining the terminal.
			_ = p.in.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
			<-copied
		}
		_ = p.in.Close()
		if cleanupErr != nil {
			_, _ = (writer{p, 1}).Write([]byte(cleanupErr.Error() + "\n"))
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		code := -1
		if cmd.ProcessState != nil {
			code = cmd.ProcessState.ExitCode()
			if st, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok && st.Signaled() {
				p.Signal = unix.SignalName(st.Signal())
				code = 128 + int(st.Signal())
			}
		}
		if cleanupErr != nil {
			p.Error = cleanupErr.Error()
			if code == 0 {
				code = 1
			}
		}
		p.ExitCode = &code
		p.State = "exited"
	})
	m.mu.Unlock()
	locked = false
	_ = ack.SetReadDeadline(time.Now().Add(10 * time.Second))
	var ready [1]byte
	_, err = io.ReadFull(ack, ready[:])
	if err != nil || ready[0] != 1 {
		_ = p.signal(unix.SIGKILL)
		close(p.ready)
		<-p.finished
		p.mu.Lock()
		page := p.out.page(p.Info, p.out.start)
		p.mu.Unlock()
		var message strings.Builder
		for _, f := range page.Frames {
			if f.Channel == "stderr" || f.Channel == "pty" {
				message.Write(f.Data)
			}
		}
		return Info{}, fmt.Errorf("start sandbox command: %v: %s", err, strings.TrimSpace(message.String()))
	}
	close(p.ready)
	return p.info(), nil
}

func (p *child) info() Info {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.Info
}

func (m *Manager) get(id string) (*child, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, p := range m.processes {
		if p.ID == id {
			return p, nil
		}
	}
	return nil, ErrNotFound
}

func (m *Manager) List() []Info {
	m.mu.Lock()
	defer m.mu.Unlock()
	list := make([]Info, 0, len(m.processes))
	for _, p := range m.processes {
		list = append(list, p.info())
	}
	return list
}

func (m *Manager) Read(id string, offset int64) (Page, error) {
	p, err := m.get(id)
	if err != nil {
		return Page{}, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if offset < 0 || offset > p.out.end {
		return Page{}, errors.New("output offset outside process stream")
	}
	return p.out.page(p.Info, offset), nil
}

func (p *child) signal(sig syscall.Signal) error {
	if sig != unix.SIGKILL {
		<-p.ready
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.reaped {
		return os.ErrProcessDone
	}
	return unix.Kill(-p.cmd.Process.Pid, sig)
}

func (m *Manager) Signal(id, name string) (Info, error) {
	p, err := m.get(id)
	if err != nil {
		return Info{}, err
	}
	sig := unix.SignalNum("SIG" + strings.TrimPrefix(strings.ToUpper(name), "SIG"))
	if sig != unix.SIGTERM && sig != unix.SIGKILL && sig != unix.SIGINT && sig != unix.SIGHUP {
		return Info{}, errors.New("unsupported process signal")
	}
	err = p.signal(sig)
	return p.info(), err
}

func (m *Manager) Resize(id string, rows, cols uint16) (Info, error) {
	p, err := m.get(id)
	if err != nil {
		return Info{}, err
	}
	if !p.PTY {
		return Info{}, errors.New("process has no terminal")
	}
	return p.info(), Resize(p.in, rows, cols)
}

func (m *Manager) Input(id string, b []byte, eof bool) (Info, error) {
	if len(b) > MaxRead {
		return Info{}, errors.New("input exceeds 64 KiB")
	}
	p, err := m.get(id)
	if err != nil {
		return Info{}, err
	}
	if !p.inputMu.TryLock() {
		return Info{}, errors.New("process input busy")
	}
	defer p.inputMu.Unlock()
	if !p.PTY && eof && len(b) == 0 {
		return p.info(), p.in.Close()
	}
	if err = p.in.SetWriteDeadline(time.Now().Add(time.Second)); err != nil {
		return Info{}, err
	}
	if len(b) > 0 {
		n, err := p.in.Write(b)
		if err != nil {
			return Info{}, fmt.Errorf("wrote %d input bytes: %w", n, err)
		}
	}
	if eof {
		if p.PTY {
			_, err = p.in.Write([]byte{4})
		} else {
			err = p.in.Close()
		}
	}
	return p.info(), err
}

func (m *Manager) Close() {
	m.mu.Lock()
	m.closed = true
	for _, p := range m.processes {
		_ = p.signal(unix.SIGKILL)
	}
	m.mu.Unlock()
	m.work.Wait()
}

func (m *Manager) Active() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, p := range m.processes {
		if p.info().State == "running" {
			return true
		}
	}
	return false
}
