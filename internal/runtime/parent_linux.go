package runtime

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"syscall"
	"time"

	"github.com/hejw/basalt/internal/cgroups"
	taskid "github.com/hejw/basalt/internal/core/id"
	"github.com/hejw/basalt/internal/core/netutil"
	"github.com/hejw/basalt/internal/core/storage"
	"github.com/hejw/basalt/internal/image"
	"github.com/hejw/basalt/internal/network"
	"github.com/hejw/basalt/internal/policy"
	"github.com/hejw/basalt/internal/state"
	"github.com/hejw/basalt/internal/volume"
)

// Set the namespace flags at construction so every init command is isolated.
// When hostNet is true (--network host), CLONE_NEWNET is omitted while UTS,
// PID, mount, and IPC namespaces remain isolated.
func setInitNamespaces(cmd *exec.Cmd, hostNet bool) {
	flags := uintptr(syscall.CLONE_NEWUTS | syscall.CLONE_NEWPID | syscall.CLONE_NEWNS | syscall.CLONE_NEWIPC)
	if !hostNet {
		flags |= syscall.CLONE_NEWNET
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags: flags,
	}
}

// Run starts a container in the default store.
func Run(spec ContainerSpec) (string, error) { return RunAt(state.DefaultStore(), spec) }

type startupOps struct {
	group    func(string) (*cgroups.Cgroup, error)
	command  func(ContainerSpec, string, *os.File) *exec.Cmd
	network  func(string, network.Request) (*network.Result, error)
	teardown func(string, string, string, string, []network.PortMapping) error
	save     func(*state.Container) error
	release  func(*os.File) error
}

func RunAt(st *state.Store, spec ContainerSpec) (string, error) {
	caps, err := policy.NormalizeCapabilities(spec.Capabilities)
	if err != nil {
		return "", err
	}
	spec.Capabilities = caps
	isMacvlan := network.IsMacvlanMode(spec.NetworkMode)
	if isMacvlan {
		if _, _, err := network.ParseMacvlanMode(spec.NetworkMode); err != nil {
			return "", err
		}
	}
	if rootlessService() {
		if spec.Privileged {
			return "", errors.New("rootless services cannot be privileged")
		}
		if spec.NetworkMode == network.ModeHost {
			return "", errors.New("rootless services cannot use host networking")
		}
		if isMacvlan {
			return "", errors.New("rootless services cannot use macvlan networking")
		}
		if len(spec.Capabilities) > 0 {
			return "", errors.New("rootless services cannot add Linux capabilities")
		}
	}
	if os.Geteuid() != 0 && (spec.NetworkMode == network.ModeHost || isMacvlan || len(spec.Capabilities) > 0) {
		return "", errors.New("host/macvlan networking and Linux capabilities require root")
	}
	if spec.Privileged && len(spec.Capabilities) > 0 {
		return "", errors.New("--cap-add cannot be combined with --privileged")
	}
	if (spec.NetworkMode == network.ModeHost || isMacvlan) && len(spec.Ports) > 0 {
		return "", errors.New("port publishing requires bridge networking")
	}
	spec.restricted = !spec.Privileged
	spec.hostUserNS = spec.restricted && len(spec.Capabilities) > 0
	if spec.restricted && spec.Image == "" {
		return "", errors.New("an isolated container requires --image; host filesystem access requires --privileged")
	}
	if spec.Policy != nil && (!spec.restricted || len(spec.Capabilities) > 0 || spec.NetworkMode != network.ModeNone && spec.NetworkMode != network.ModeEgress || len(spec.Ports) > 0) {
		return "", errors.New("service policy requires a restricted none or egress container without extra capabilities")
	}
	if spec.NetworkMode == network.ModeEgress && spec.Policy == nil {
		return "", errors.New("classic egress services require a policy")
	}
	ops := startupOps{
		group:    cgroups.New,
		command:  buildInitCommand,
		network:  network.Setup,
		teardown: network.Teardown,
		save:     st.Save,
		release: func(w *os.File) error {
			_, err := w.Write([]byte{syncReady})
			return err
		},
	}
	if rootlessService() {
		ops.network = rootlessNetwork
	}
	return startContainer(st, spec, ops)
}

type startup struct {
	restarting bool
	store      *state.Store
	container  *state.Container
	ops        startupOps
	unmount    func() error
	group      *cgroups.Cgroup
	child      *exec.Cmd
	network    *network.Result
}

func (s *startup) rollback() error {
	var err error
	c := s.container
	c.Status = state.StatusExited
	if s.child != nil {
		if e := s.child.Process.Kill(); e != nil && !errors.Is(e, os.ErrProcessDone) {
			c.Status = state.StatusRunning
			return e
		}
		_ = s.child.Wait()
	}
	if s.network != nil {
		err = s.ops.teardown(s.store.Root, c.ID, s.network.HostVeth, s.network.IP, c.Ports)
		if err == nil {
			c.IP, c.HostVeth, c.Ports = "", "", nil
		}
	}
	if s.group != nil {
		err = errors.Join(err, s.group.Delete())
	}
	if s.unmount != nil {
		err = errors.Join(err, s.unmount())
	}
	if err != nil {
		return err
	}
	if s.restarting {
		c.PID = 0
		c.Rootfs = ""
		c.CgroupID = ""
		return s.store.Save(c)
	}
	return s.store.Remove(c.ID)
}

func (s *startup) prepare(spec *ContainerSpec, w io.Writer) error {
	c := s.container
	if spec.restricted && !spec.hostUserNS {
		ids, err := allocateServiceIDs(storage.ContainerDir(s.store.Root, c.ID))
		if err != nil {
			return err
		}
		if c.ServiceUID != 0 && (c.ServiceUID != ids.UID || c.ServiceGID != ids.GID) {
			return errors.New("subordinate ID reservation differs from the existing container")
		}
		c.ServiceUID, c.ServiceGID = ids.UID, ids.GID
		spec.serviceUID, spec.serviceGID = ids.UID, ids.GID
	}
	if spec.Image != "" {
		rootfs, m, cleanup, err := prepareRootfs(image.NewStore(s.store.Root), spec.Image, c.ID, spec.serviceUID, spec.serviceGID)
		if err != nil {
			return err
		}
		c.Rootfs, s.unmount = rootfs, cleanup
		spec.ImageEnv = m.Env
		if err = spec.Policy.CheckEnv(spec.ImageEnv); err != nil {
			return err
		}
		if spec.Policy != nil && spec.NetworkMode == network.ModeEgress {
			spec.Env = spec.Policy.TrustEnv(netutil.ProxyEnv(spec.Env, serviceProxyURL), serviceCAFile)
		}
		if spec.WorkingDir == "" {
			spec.WorkingDir = m.WorkingDir
		}
		if len(spec.Args) == 0 {
			spec.Args = append(append([]string{}, m.Entrypoint...), m.Cmd...)
		}
		if spec.NetworkMode == network.ModeHost || network.IsMacvlanMode(spec.NetworkMode) {
			if err = writeHostResolvConf(rootfs); err != nil {
				fmt.Fprintf(w, "basalt: warning: write resolv.conf: %v\n", err)
			}
		} else if spec.NetworkMode != network.ModeNone && spec.NetworkMode != network.ModeEgress {
			if err = writeResolvConf(rootfs); err != nil {
				fmt.Fprintf(w, "basalt: warning: write resolv.conf: %v\n", err)
			}
		}
	}
	if len(spec.Args) == 0 {
		return fmt.Errorf("no command to run: image %q has no entrypoint or cmd; specify a command", spec.Image)
	}
	c.ImageEnv, c.Env, c.WorkingDir = spec.ImageEnv, spec.Env, spec.WorkingDir
	c.Cmd = spec.Args
	if spec.Memory == "" && spec.CPU == "" && !spec.restricted {
		return nil
	}
	group, err := s.ops.group(c.ID)
	if err != nil {
		return err
	}
	s.group = group
	c.CgroupID = c.ID
	if spec.restricted {
		maxPids := cgroups.DefaultPidsMax
		if spec.Policy != nil && spec.Policy.PidsMax > 0 {
			maxPids = spec.Policy.PidsMax
		}
		if err := group.SetPids(maxPids); err != nil {
			return err
		}
	}
	if spec.Memory != "" {
		if err = group.SetMemory(spec.Memory); err != nil {
			return err
		}
	}
	if spec.CPU != "" {
		return group.SetCPU(spec.CPU)
	}
	return nil
}

func startContainer(st *state.Store, spec ContainerSpec, ops startupOps) (string, error) {
	id := spec.ID
	var err error
	if id == "" {
		id, err = newContainerID()
		if err != nil {
			return "", err
		}
	} else if !taskid.Valid(id) {
		return "", errors.New("invalid assigned container ID")
	}
	dir := storage.ContainerDir(st.Root, id)
	if err = storage.PrivateStateRoot(st.Root); err != nil {
		return "", err
	}
	if err = storage.PrivateDirectory(filepath.Dir(dir)); err != nil {
		return "", err
	}
	restarting := false
	var previousIDs serviceIDs
	if err = os.Mkdir(dir, 0700); err != nil {
		if spec.ID == "" || !errors.Is(err, os.ErrExist) {
			return "", err
		}
		old, e := st.Load(id)
		if e != nil {
			return "", e
		}
		if e = st.Reconcile(old); e != nil {
			return "", e
		}
		if spec.restricted != old.Restricted || spec.hostUserNS != old.HostUserNS {
			return "", errors.New("cannot change privilege class of an existing container")
		}
		if old.Status == state.StatusRunning {
			return id, nil
		}
		if spec.restricted && !spec.hostUserNS && old.Restricted && !old.HostUserNS {
			if (old.ServiceUID == 0 || old.ServiceGID == 0) && !old.Rootless {
				return "", errors.New("legacy container ownership requires migration before restarting; retain its upper directory")
			}
			previousIDs = serviceIDs{old.ServiceUID, old.ServiceGID}
		}
		if e = releaseContainerResources(st, old); e != nil {
			return "", e
		}
		restarting = true
	}
	c := &state.Container{Rootless: rootlessService(), ServiceUID: previousIDs.UID, ServiceGID: previousIDs.GID, Restricted: spec.restricted, HostUserNS: spec.hostUserNS, NetworkMode: spec.NetworkMode, Capabilities: slices.Clone(spec.Capabilities), ID: id, Name: spec.Name, Image: spec.Image, Ports: spec.Ports, Mounts: spec.Mounts, CreatedAt: time.Now().UTC()}
	if c.Name == "" {
		c.Name = id
	}
	s := startup{restarting: restarting, store: st, container: c, ops: ops}
	warnings := spec.Stderr
	if warnings == nil {
		warnings = os.Stderr
	}
	spec.requireWorkdir = spec.WorkingDir != ""
	if err = s.prepare(&spec, warnings); err == nil {
		err = s.launch(spec, warnings)
	}
	if err != nil {
		if cleanup := s.rollback(); cleanup != nil {
			return id, errors.Join(err, fmt.Errorf("rollback container %s: %w", id, cleanup), ops.save(c))
		}
		return "", err
	}
	if spec.Detach {
		go s.child.Wait()
		return id, nil
	}
	if spec.restricted {
		sigs := make(chan os.Signal, 2)
		signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
		done := make(chan struct{})
		defer func() { signal.Stop(sigs); close(done) }()
		go func() {
			for {
				select {
				case sig := <-sigs:
					_ = s.child.Process.Signal(sig)
				case <-done:
					return
				}
			}
		}()
	}
	waitErr := s.child.Wait()
	code := 0
	if waitErr != nil {
		code = 1
		if s.child.ProcessState != nil {
			code = s.child.ProcessState.ExitCode()
			if ws, ok := s.child.ProcessState.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
				code = 128 + int(ws.Signal())
			}
		}
	}
	c.Status, c.ExitCode = state.StatusExited, &code
	if err := ops.save(c); err != nil {
		return id, fmt.Errorf("save exit status for container %s: %w", id, err)
	}
	return id, nil
}

func (s *startup) configureNetwork(spec ContainerSpec, w io.Writer) error {
	mode := spec.NetworkMode
	if mode == "" {
		mode = network.ModeBridge
	}
	if mode == network.ModeEgress {
		mode = network.ModeNone
	}
	c := s.container
	res, err := s.ops.network(s.store.Root, network.Request{ContainerID: c.ID, PID: c.PID, Mode: mode, Ports: c.Ports})
	if res != nil {
		s.network = res
		c.IP, c.HostVeth, c.Ports = res.IP, res.HostVeth, res.Ports
		if res.DNS != "" && c.Rootfs != "" {
			if dnsErr := writeImageConfig(c.Rootfs, "etc/resolv.conf", "nameserver "+res.DNS+"\n"); dnsErr != nil {
				fmt.Fprintf(w, "basalt: warning: write rootless resolv.conf: %v\n", dnsErr)
			}
		}
	}
	if err != nil {
		return fmt.Errorf("setup network: %w", err)
	}
	if c.Rootfs != "" && mode == network.ModeHost {
		hostIP := ""
		if spec.Hostname != "" && spec.Hostname != "localhost" {
			hostIP = "127.0.0.1"
		}
		if err = writeHosts(c.Rootfs, hostIP, spec.Hostname); err != nil {
			fmt.Fprintf(w, "basalt: warning: write hosts: %v\n", err)
		}
	} else if c.Rootfs != "" && mode != network.ModeNone {
		if err = writeHosts(c.Rootfs, c.IP, spec.Hostname); err != nil {
			fmt.Fprintf(w, "basalt: warning: write hosts: %v\n", err)
		}
	}
	return nil
}

func (s *startup) launch(spec ContainerSpec, warnings io.Writer) error {
	c := s.container
	reader, writer, err := os.Pipe()
	if err != nil {
		return err
	}
	defer writer.Close()
	var ready *os.File
	if spec.restricted {
		ready, spec.ready, err = os.Pipe()
		if err != nil {
			reader.Close()
			return err
		}
		defer ready.Close()
		defer spec.ready.Close()
	}
	volumes := volume.NewStore(s.store.Root)
	var guard *os.File
	var backing serviceIDs
	spec.Mounts = append([]volume.Mount(nil), spec.Mounts...)
	for i, m := range spec.Mounts {
		if !m.Named {
			continue
		}
		if guard == nil {
			guard, err = volumes.Lock()
			if err != nil {
				reader.Close()
				return err
			}
			defer guard.Close()
			if rootlessService() {
				backing = rootlessIDs()
			} else if spec.restricted && !spec.hostUserNS {
				backing, err = reserveIDs(volumeReservation)
				if err == nil {
					spec.volumeNS, err = volumeUserNS(serviceIDs{spec.serviceUID, spec.serviceGID}, backing)
				}
				if err != nil {
					reader.Close()
					return err
				}
				defer spec.volumeNS.Close()
			}
		}
		spec.Mounts[i].Source, err = volumes.Attach(m.Source, spec.restricted && !spec.hostUserNS, backing.UID, backing.GID, rootlessService())
		if err != nil {
			reader.Close()
			return err
		}
	}
	cmd := s.ops.command(spec, c.Rootfs, reader)
	if spec.restricted {
		cmd.SysProcAttr.Setsid = true
	}
	if spec.Detach {
		log, err := openLogFile(s.store.Root, c.ID)
		if err != nil {
			reader.Close()
			return err
		}
		defer log.Close()
		cmd.Stdin, cmd.Stdout, cmd.Stderr = nil, log, log
		cmd.SysProcAttr.Setsid = true
	}
	err = cmd.Start()
	if spec.ready != nil {
		spec.ready.Close()
	}
	reader.Close()
	if err != nil {
		return err
	}
	s.child = cmd
	c.PID = cmd.Process.Pid
	if s.group != nil {
		if err = s.group.AddProcess(c.PID); err != nil {
			return err
		}
	}
	if err = s.configureNetwork(spec, warnings); err != nil {
		return err
	}
	var trust []byte
	if spec.Policy != nil && spec.NetworkMode == network.ModeEgress {
		trust, err = startServiceEgress(spec, c.PID)
		if err != nil {
			return err
		}
	}
	c.Status = state.StatusRunning
	if err = s.ops.save(c); err != nil {
		return err
	}
	if err = s.ops.release(writer); err != nil {
		return fmt.Errorf("signal child to proceed: %w", err)
	}
	if spec.Policy != nil && len(spec.Policy.Secrets) > 0 {
		if err = json.NewEncoder(writer).Encode(trust); err != nil {
			return fmt.Errorf("send service trust bundle: %w", err)
		}
	}
	if ready != nil {
		if err := waitForParent(ready); err != nil {
			return fmt.Errorf("isolated payload startup: %w", err)
		}
	}
	return nil
}
