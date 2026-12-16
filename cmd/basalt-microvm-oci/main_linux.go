//go:build linux

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/hejw/basalt/internal/core/netutil"
	"github.com/hejw/basalt/internal/core/storage"
	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/driver/microvm"
	"github.com/hejw/basalt/internal/ocispec"
	"github.com/hejw/basalt/internal/rpc"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string) error {
	root := "/run/basalt-microvm-oci"
	index := -1
	for i := 0; i < len(args); i++ {
		opt, val, has := strings.Cut(args[i], "=")
		switch opt {
		case "--root", "--log", "--log-format", "--rootless":
			if !has {
				i++
				if i == len(args) {
					return fmt.Errorf("missing %s value", opt)
				}
				val = args[i]
			}
			if opt == "--root" {
				if !filepath.IsAbs(val) || filepath.Clean(val) != val || val == "/" {
					return errors.New("invalid runtime state root")
				}
				root = filepath.Join(val, "basalt-microvm")
			}
		case "--systemd-cgroup", "--debug":
		default:
			index = i
		}
		if index >= 0 {
			break
		}
	}
	if index < 0 {
		return errors.New("expected OCI operation")
	}
	if err := storage.PrivateDirectory(root); err != nil {
		return err
	}
	store := PodStore{Root: root}
	op := args[index]
	tail := args[index+1:]

	switch op {
	case "--version":
		fmt.Println("basalt-microvm-oci spec 1.1.0")
		return nil
	case "features":
		return json.NewEncoder(os.Stdout).Encode(map[string]any{
			"ociVersionMin": "1.0.0",
			"ociVersionMax": "1.2.0",
			"hooks":         []string{},
			"mountOptions":  []string{"ro", "nosuid", "nodev", "noexec", "bind", "rbind"},
			"linux":         map[string]any{"namespaces": []string{"mount", "pid", "ipc", "uts", "network", "user", "cgroup"}},
		})
	case "list":
		list, err := store.ListContainers()
		if err != nil {
			return err
		}
		states := make([]OCIState, 0, len(list))
		for _, c := range list {
			states = append(states, c.OCIState())
		}
		return json.NewEncoder(os.Stdout).Encode(states)
	case "create":
		return opCreate(store, tail)
	case "start":
		return opStart(store, tail)
	case "state":
		return opState(store, tail)
	case "exec":
		return opExec(store, tail)
	case "kill":
		return opKill(store, tail)
	case "delete":
		return opDelete(store, tail)
	case "ps":
		return json.NewEncoder(os.Stdout).Encode([]int{})
	default:
		return fmt.Errorf("unsupported OCI microVM operation %q", op)
	}
}

func openMicroVMBackend(root string) (*microvm.Backend, error) {
	cfgPath := os.Getenv("BASALT_VM_CONFIG")
	if cfgPath == "" {
		cfgPath = "/etc/basalt/microvm.json"
	}
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	return microvm.OpenBackend(cfgPath, root, exe)
}

func opCreate(store PodStore, tail []string) error {
	if len(tail) == 0 || !validContainerID.MatchString(tail[len(tail)-1]) {
		return errors.New("invalid OCI container ID")
	}
	cid := tail[len(tail)-1]
	bundleDir, pidFile := ".", ""
	for i := 0; i < len(tail)-1; i++ {
		key, val, inline := strings.Cut(tail[i], "=")
		switch key {
		case "--bundle", "-b", "--pid-file", "--console-socket", "--preserve-fds":
			if !inline {
				i++
				if i >= len(tail)-1 {
					return fmt.Errorf("missing %s value", key)
				}
				val = tail[i]
			}
			switch key {
			case "--bundle", "-b":
				bundleDir = val
			case "--pid-file":
				pidFile = val
			}
		case "--no-new-keyring":
		default:
			return fmt.Errorf("unsupported OCI create option %s", key)
		}
	}
	absBundle, err := filepath.Abs(bundleDir)
	if err != nil {
		return err
	}
	b, spec, err := ocispec.Read(absBundle)
	if err != nil {
		return err
	}
	meta, err := ParseAnnotations(cid, b.Annotations)
	if err != nil {
		return err
	}
	if _, err := ExtractBlockDevices(b); err != nil {
		return err
	}
	if meta.Policy != nil {
		spec.Policy = meta.Policy
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	if meta.Role == RoleSandbox {
		netNSPath := ""
		if b.Linux != nil {
			for _, ns := range b.Linux.Namespaces {
				if ns.Type == "network" && ns.Path != "" {
					netNSPath = ns.Path
					break
				}
			}
		}
		var pn *PodNetwork
		if netNSPath != "" {
			pn, err = BridgePodNetNS(netNSPath, meta.SandboxID)
			if err != nil {
				return err
			}
		}
		backend, err := openMicroVMBackend(store.Root)
		if err != nil {
			if pn != nil {
				_ = TeardownPodNetNS(netNSPath, pn.TapName)
			}
			return err
		}
		spec.Driver = driver.MicroVM
		spec.Mode = driver.ModeSession
		inst, err := backend.Create(ctx, spec)
		if err != nil {
			if pn != nil {
				_ = TeardownPodNetNS(netNSPath, pn.TapName)
			}
			return err
		}
		if err := backend.Start(ctx, inst.ID); err != nil {
			_ = backend.Remove(context.WithoutCancel(ctx), inst.ID, true)
			if pn != nil {
				_ = TeardownPodNetNS(netNSPath, pn.TapName)
			}
			return err
		}
		pod := PodRecord{
			ID:        meta.SandboxID,
			TaskID:    inst.ID,
			ToolsSock: filepath.Join(netutil.RunDir, inst.ID, "tools.sock"),
			NetNSPath: netNSPath,
			CreatedAt: time.Now().UTC(),
		}
		if pn != nil {
			pod.TapName = pn.TapName
			pod.GuestIP = pn.GuestIP
		}
		if err := store.SavePod(pod); err != nil {
			return err
		}
	} else {
		if _, err := store.LoadPod(meta.SandboxID); err != nil {
			return fmt.Errorf("parent sandbox pod %q not found: %w", meta.SandboxID, err)
		}
	}

	rec := ContainerRecord{
		ID:          cid,
		SandboxID:   meta.SandboxID,
		Role:        meta.Role,
		Status:      "created",
		PID:         os.Getpid(),
		Bundle:      absBundle,
		Args:        b.Process.Args,
		Env:         b.Process.Env,
		WorkingDir:  b.Process.Cwd,
		Annotations: b.Annotations,
		CreatedAt:   time.Now().UTC(),
	}
	if err := store.SaveContainer(rec); err != nil {
		return err
	}
	if pidFile != "" {
		if err := os.WriteFile(pidFile, []byte(strconv.Itoa(rec.PID)), 0600); err != nil {
			return err
		}
	}
	return nil
}

func opStart(store PodStore, tail []string) error {
	if len(tail) != 1 || !validContainerID.MatchString(tail[0]) {
		return errors.New("start requires a valid container ID")
	}
	rec, err := store.LoadContainer(tail[0])
	if err != nil {
		return err
	}
	pod, err := store.LoadPod(rec.SandboxID)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if rec.Role == RoleContainer && len(rec.Args) > 0 {
		res, err := rpc.Local(pod.ToolsSock).Call(ctx, rpc.Request{
			Op:         rpc.OpProcessStart,
			Args:       rec.Args,
			Env:        rec.Env,
			WorkingDir: rec.WorkingDir,
		})
		if err != nil {
			return err
		}
		var pinfo struct {
			ProcessID string `json:"process_id"`
		}
		if json.Unmarshal(res.Data, &pinfo) == nil && pinfo.ProcessID != "" {
			rec.ProcessID = pinfo.ProcessID
		}
	}
	rec.Status = "running"
	return store.SaveContainer(rec)
}

func opState(store PodStore, tail []string) error {
	if len(tail) != 1 || !validContainerID.MatchString(tail[0]) {
		return errors.New("state requires a valid container ID")
	}
	rec, err := store.LoadContainer(tail[0])
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(rec.OCIState())
}

func opExec(store PodStore, tail []string) error {
	valueFlags := []string{"--cwd", "--env", "-e", "--user", "-u", "--pid-file", "--console-socket", "--preserve-fds"}
	var env []string
	var cwd string
	pos := -1
	for i := 0; i < len(tail); i++ {
		a := tail[i]
		if a == "--" {
			pos = i + 1
			break
		}
		if !strings.HasPrefix(a, "-") {
			pos = i
			break
		}
		key, val, hasVal := strings.Cut(a, "=")
		switch key {
		case "--privileged", "--cap", "-p", "--process", "--apparmor", "--process-label":
			return fmt.Errorf("OCI exec option %s is not allowed", key)
		case "--no-new-privs":
			if hasVal && val == "false" {
				return errors.New("OCI exec cannot disable no-new-privs")
			}
			continue
		}
		if slices.Contains(valueFlags, key) {
			if !hasVal {
				i++
				if i >= len(tail) {
					return fmt.Errorf("missing value for %s", key)
				}
				val = tail[i]
			}
			switch key {
			case "--cwd":
				cwd = val
			case "--env", "-e":
				env = append(env, val)
			}
		}
	}
	if pos < 0 || pos+1 >= len(tail) {
		return errors.New("usage: exec [options] CONTAINER_ID COMMAND [ARGS...]")
	}
	rec, err := store.LoadContainer(tail[pos])
	if err != nil {
		return err
	}
	pod, err := store.LoadPod(rec.SandboxID)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	res, err := rpc.Local(pod.ToolsSock).Call(ctx, rpc.Request{
		Op:         rpc.OpExec,
		Args:       tail[pos+1:],
		Env:        env,
		WorkingDir: cwd,
	})
	if err != nil {
		return err
	}
	if res.Stdout != "" {
		_, _ = os.Stdout.WriteString(res.Stdout)
	}
	if res.Stderr != "" {
		_, _ = os.Stderr.WriteString(res.Stderr)
	}
	if res.ExitCode != 0 {
		os.Exit(res.ExitCode)
	}
	return nil
}

func opKill(store PodStore, tail []string) error {
	if len(tail) == 0 || !validContainerID.MatchString(tail[0]) {
		return errors.New("kill requires a valid container ID")
	}
	sig := "TERM"
	if len(tail) >= 2 && tail[1] != "" {
		sig = strings.TrimPrefix(strings.ToUpper(tail[1]), "SIG")
	}
	rec, err := store.LoadContainer(tail[0])
	if err != nil {
		return err
	}
	pod, err := store.LoadPod(rec.SandboxID)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if rec.Role == RoleContainer && rec.ProcessID != "" {
		_, err = rpc.Local(pod.ToolsSock).Call(ctx, rpc.Request{
			Op:        rpc.OpProcessSignal,
			ProcessID: rec.ProcessID,
			Signal:    sig,
		})
		if err != nil {
			return err
		}
	}
	rec.Status = "stopped"
	return store.SaveContainer(rec)
}

func opDelete(store PodStore, tail []string) error {
	cid := ""
	for _, a := range tail {
		if !strings.HasPrefix(a, "-") {
			cid = a
		}
	}
	if !validContainerID.MatchString(cid) {
		return errors.New("delete requires a valid container ID")
	}
	rec, err := store.LoadContainer(cid)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if rec.Role == RoleSandbox {
		if pod, err := store.LoadPod(rec.SandboxID); err == nil {
			if backend, err := openMicroVMBackend(store.Root); err == nil {
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				_ = backend.Remove(ctx, pod.TaskID, true)
				cancel()
			}
			_ = TeardownPodNetNS(pod.NetNSPath, pod.TapName)
			_ = store.DeletePod(pod.ID)
		}
	}
	return store.DeleteContainer(cid)
}
