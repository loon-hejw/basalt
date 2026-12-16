package runtime

import (
	"errors"
	"io"
	"os"
	"os/signal"
	"time"

	"github.com/hejw/basalt/internal/procman"
	"github.com/hejw/basalt/internal/state"
	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

// ExecTerminal connects a new controlling terminal to a classic container exec.
func ExecTerminal(st *state.Store, id string, args []string, interactive bool, stdin io.Reader, stdout io.Writer) error {
	rows, cols := uint16(24), uint16(80)
	f, _ := stdin.(*os.File)
	sizeFile := f
	if f == nil || !term.IsTerminal(int(f.Fd())) {
		if out, ok := stdout.(*os.File); ok {
			sizeFile = out
		}
	}
	size := func() {
		if sizeFile != nil {
			if w, h, e := term.GetSize(int(sizeFile.Fd())); e == nil && w > 0 && h > 0 {
				rows, cols = uint16(h), uint16(w)
			}
		}
	}
	size()
	master, slave, err := procman.OpenPTY(rows, cols)
	if err != nil {
		return err
	}
	defer master.Close()
	var restore *term.State
	if interactive && f != nil && term.IsTerminal(int(f.Fd())) {
		restore, err = term.MakeRaw(int(f.Fd()))
		if err != nil {
			slave.Close()
			return err
		}
		defer term.Restore(int(f.Fd()), restore)
	}
	resized := make(chan os.Signal, 1)
	signal.Notify(resized, unix.SIGWINCH)
	defer signal.Stop(resized)
	done := make(chan struct{})
	defer close(done)
	go func() {
		for {
			select {
			case <-resized:
				size()
				_ = procman.Resize(master, rows, cols)
			case <-done:
				return
			}
		}
	}()
	output := make(chan struct{})
	go func() { _, _ = io.Copy(stdout, master); close(output) }()
	var stopInput func()
	if interactive && f != nil {
		wake, err := unix.Eventfd(0, unix.EFD_CLOEXEC|unix.EFD_NONBLOCK)
		if err != nil {
			slave.Close()
			return err
		}
		inputDone := make(chan struct{})
		go func() {
			defer close(inputDone)
			var b [8192]byte
			poll := []unix.PollFd{{Fd: int32(f.Fd()), Events: unix.POLLIN}, {Fd: int32(wake), Events: unix.POLLIN}}
			for {
				_, e := unix.Poll(poll, -1)
				if errors.Is(e, unix.EINTR) {
					continue
				}
				if e != nil || poll[1].Revents != 0 {
					return
				}
				n, e := f.Read(b[:])
				if n > 0 {
					if _, e := master.Write(b[:n]); e != nil {
						return
					}
				}
				if e != nil {
					_, _ = master.Write([]byte{4})
					return
				}
			}
		}()
		stopInput = func() { _, _ = unix.Write(wake, []byte{1, 0, 0, 0, 0, 0, 0, 0}); <-inputDone; unix.Close(wake) }
	} else if interactive {
		go func() { _, _ = io.Copy(master, stdin); _, _ = master.Write([]byte{4}) }()
	}
	err = execWithIO(st, id, args, slave, slave, slave, true)
	slave.Close()
	_ = master.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
	<-output
	master.Close()
	if stopInput != nil {
		stopInput()
	}
	return err
}
