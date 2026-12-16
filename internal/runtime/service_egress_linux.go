package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"runtime"
	"syscall"
	"time"

	"github.com/hejw/basalt/internal/egress"
	"github.com/hejw/basalt/internal/policy"
	"golang.org/x/sys/unix"
)

const (
	ServiceProxyCommand = "__service_egress"
	serviceProxyAddress = "127.0.0.1:3128"
	serviceProxyURL     = "http://" + serviceProxyAddress
	serviceCAFile       = "/dev/basalt-service-ca.pem"
)

type proxyReady struct {
	CA    []byte
	Error string
}

// The service may outlive the CLI. Its host-side broker watches the actual
// supervisor's pidfd, including during a failed start or a detached stop.
func startServiceEgress(spec ContainerSpec, pid int) ([]byte, error) {
	ns, err := os.Open(fmt.Sprintf("/proc/%d/ns/net", pid))
	if err != nil {
		return nil, err
	}
	defer ns.Close()
	fd, err := unix.PidfdOpen(pid, 0)
	if err != nil {
		return nil, err
	}
	supervisor := os.NewFile(uintptr(fd), "service pidfd")
	defer supervisor.Close()
	ready, reply, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer ready.Close()
	data, _ := json.Marshal(spec.Policy)
	cmd := exec.Command("/proc/self/exe", ServiceProxyCommand)
	cmd.Env = []string{envServicePolicy + "=" + string(data), "BASALT_PROXY_TENANT=" + spec.Tenant,
		"BASALT_PROXY_OWNER=" + spec.Owner, "BASALT_CREDENTIALS=" + os.Getenv("BASALT_CREDENTIALS")}
	cmd.ExtraFiles = []*os.File{ns, supervisor, reply}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	err = cmd.Start()
	reply.Close()
	if err != nil {
		return nil, err
	}
	var result proxyReady
	if err = ready.SetReadDeadline(time.Now().Add(20 * time.Second)); err == nil {
		err = json.NewDecoder(io.LimitReader(ready, 4<<20)).Decode(&result)
	}
	if err != nil || result.Error != "" {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		if err != nil {
			return nil, fmt.Errorf("start service egress: %w", err)
		}
		return nil, errors.New(result.Error)
	}
	go cmd.Wait()
	return result.CA, nil
}

// ServeServiceProxy listens on the workload's loopback. Only the temporary
// thread creating the listener enters its netns; every outbound dial uses the host.
func ServeServiceProxy() error {
	namespace, supervisor, ready := os.NewFile(3, "service netns"), os.NewFile(4, "service pidfd"), os.NewFile(5, "proxy ready")
	defer namespace.Close()
	defer supervisor.Close()
	defer ready.Close()
	var restriction policy.Policy
	p := &egress.Policy{}
	var ca []byte
	err := json.Unmarshal([]byte(os.Getenv(envServicePolicy)), &restriction)
	if err == nil {
		ca, err = p.Configure(&restriction, os.Getenv("BASALT_PROXY_TENANT"), os.Getenv("BASALT_PROXY_OWNER"))
	}
	if err == nil && len(ca) > 0 {
		ca, err = policy.TrustBundle(ca)
	}
	var listener net.Listener
	if err == nil {
		done := make(chan struct{})
		go func() {
			defer close(done)
			runtime.LockOSThread() // Exiting discards the thread and its network namespace.
			if err = unix.Setns(int(namespace.Fd()), unix.CLONE_NEWNET); err == nil {
				listener, err = net.Listen("tcp4", serviceProxyAddress)
			}
		}()
		<-done
	}
	if err != nil {
		_ = json.NewEncoder(ready).Encode(proxyReady{Error: err.Error()})
		return err
	}
	defer listener.Close()
	if err = json.NewEncoder(ready).Encode(proxyReady{CA: ca}); err != nil {
		return err
	}
	ready.Close()
	server := egress.NewServer(context.Background(), p)
	go func() {
		poll := []unix.PollFd{{Fd: int32(supervisor.Fd()), Events: unix.POLLIN}}
		for {
			if _, err := unix.Poll(poll, -1); err != unix.EINTR {
				server.Close()
				return
			}
		}
	}()
	return server.Serve(listener)
}

func installServiceCA(pipe *os.File) error {
	var bundle []byte
	if err := json.NewDecoder(io.LimitReader(pipe, 4<<20)).Decode(&bundle); err != nil {
		return err
	}
	if len(bundle) == 0 {
		return errors.New("empty service egress CA")
	}
	f, err := os.OpenFile(serviceCAFile, os.O_WRONLY|os.O_CREATE|os.O_EXCL|unix.O_NOFOLLOW, 0444)
	if err != nil {
		return err
	}
	_, err = f.Write(bundle)
	return errors.Join(err, f.Close())
}
