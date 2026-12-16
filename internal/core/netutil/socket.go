package netutil

import (
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"

	taskid "github.com/hejw/basalt/internal/core/id"
)

const RunDir = "/run/basalt-sandbox"
const NativeProxySocket = "/run/basalt-proxy.sock"

func ToolsSocket(id string) (string, error) {
	if !taskid.Valid(id) {
		return "", errors.New("invalid task ID")
	}
	return filepath.Join(RunDir, id, "tools.sock"), nil
}

// Half-close each destination so protocols can finish sending their response.
func Relay(a, b net.Conn) {
	defer a.Close()
	defer b.Close()
	done := make(chan struct{}, 1)
	transfer := func(dst, src net.Conn) {
		_, _ = io.Copy(dst, src)
		if cw, ok := dst.(interface{ CloseWrite() error }); ok {
			_ = cw.CloseWrite()
		}
	}
	go func() { transfer(a, b); done <- struct{}{} }()
	transfer(b, a)
	<-done
}

func PrivateListener(path string, uid int) (net.Listener, error) {
	l, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	if err = os.Chmod(path, 0600); err == nil && uid >= 0 {
		err = os.Chown(path, uid, -1)
	}
	if err != nil {
		l.Close()
		return nil, err
	}
	return l, nil
}

func Forward(l net.Listener, dial func() (net.Conn, error)) error {
	for {
		client, err := l.Accept()
		if err != nil {
			return err
		}
		go func() {
			up, err := dial()
			if err != nil {
				client.Close()
				return
			}
			Relay(client, up)
		}()
	}
}
