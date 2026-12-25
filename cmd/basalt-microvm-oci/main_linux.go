//go:build linux

package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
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
	root, _, index, err := ocispec.ParseGlobalArgs(args, "/run/basalt-microvm-oci", "basalt-microvm")
	if err != nil {
		return err
	}
	if err := storage.PrivateDirectory(root); err != nil {
		return err
	}
	store, op, tail := PodStore{Root: root}, args[index], args[index+1:]
	switch op {
	case "--version":
		fmt.Println("basalt-microvm-oci spec 1.1.0")
		return nil
	case "features":
		return json.NewEncoder(os.Stdout).Encode(map[string]any{
			"ociVersionMin": "1.0.0", "ociVersionMax": "1.2.0", "hooks": []string{},
			"mountOptions": []string{"ro", "nosuid", "nodev", "noexec", "bind", "rbind"},
			"linux":        map[string]any{"namespaces": []string{"mount", "pid", "ipc", "uts", "network", "user", "cgroup"}},
		})
	case "list":
		list, err := store.ListContainers()
		if err != nil {
			return err
		}
		states := make([]OCIState, len(list))
		for i, c := range list {
			states[i] = c.OCIState()
		}
		return json.NewEncoder(os.Stdout).Encode(states)
	case "create":
		return opCreate(store, tail)
	case "start":
		return opStart(store, tail)
	case "state":
		if len(tail) != 1 || !validContainerID.MatchString(tail[0]) {
			return errors.New("state requires a valid container ID")
		}
		rec, err := store.LoadContainer(tail[0])
		if err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(rec.OCIState())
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
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	return microvm.OpenBackend(cmp.Or(os.Getenv("BASALT_VM_CONFIG"), "/etc/basalt/microvm.json"), root, exe)
}

func loadAndCall(store PodStore, cid string, timeout time.Duration, req rpc.Request) (ContainerRecord, rpc.Result, error) {
	rec, err := store.LoadContainer(cid)
	if err != nil {
		return rec, rpc.Result{}, err
	}
	pod, err := store.LoadPod(rec.SandboxID)
	if err != nil {
		return rec, rpc.Result{}, err
	}
	if req.Op == "" {
		return rec, rpc.Result{}, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	res, err := rpc.Local(pod.ToolsSock).Call(ctx, req)
	return rec, res, err
}

func opCreate(store PodStore, tail []string) (err error) {
	if len(tail) == 0 || !ocispec.ValidID(tail[len(tail)-1]) {
		return errors.New("invalid OCI container ID")
	}
	cid := tail[len(tail)-1]
	bundleDir, pidFile, _, err := ocispec.ParseCreateArgs(tail)
	if err != nil {
		return err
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
		var backend *microvm.Backend
		var instID string
		defer func() {
			if err != nil {
				if backend != nil && instID != "" {
					_ = backend.Remove(context.WithoutCancel(ctx), instID, true)
				}
				if pn != nil {
					_ = TeardownPodNetNS(netNSPath, pn.TapName)
				}
			}
		}()
		if netNSPath != "" {
			if pn, err = BridgePodNetNS(netNSPath, meta.SandboxID); err != nil {
				return err
			}
		}
		if backend, err = openMicroVMBackend(store.Root); err != nil {
			return err
		}
		spec.Driver, spec.Mode = driver.MicroVM, driver.ModeSession
		inst, cerr := backend.Create(ctx, spec)
		if cerr != nil {
			return cerr
		}
		instID = inst.ID
		if err = backend.Start(ctx, instID); err != nil {
			return err
		}
		pod := PodRecord{
			ID: meta.SandboxID, TaskID: instID,
			ToolsSock: filepath.Join(netutil.RunDir, instID, "tools.sock"),
			NetNSPath: netNSPath, CreatedAt: time.Now().UTC(),
		}
		if pn != nil {
			pod.TapName, pod.GuestIP = pn.TapName, pn.GuestIP
		}
		if err = store.SavePod(pod); err != nil {
			return err
		}
	} else if _, err := store.LoadPod(meta.SandboxID); err != nil {
		return fmt.Errorf("parent sandbox pod %q not found: %w", meta.SandboxID, err)
	}

	rec := ContainerRecord{
		ID: cid, SandboxID: meta.SandboxID, Role: meta.Role, Status: "created",
		PID: os.Getpid(), Bundle: absBundle, Args: b.Process.Args, Env: b.Process.Env,
		WorkingDir: b.Process.Cwd, Annotations: b.Annotations, CreatedAt: time.Now().UTC(),
	}
	if err = store.SaveContainer(rec); err != nil {
		return err
	}
	if pidFile != "" {
		return os.WriteFile(pidFile, []byte(strconv.Itoa(rec.PID)), 0600)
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
	var req rpc.Request
	if rec.Role == RoleContainer && len(rec.Args) > 0 {
		req = rpc.Request{Op: rpc.OpProcessStart, Args: rec.Args, Env: rec.Env, WorkingDir: rec.WorkingDir}
	}
	rec, res, err := loadAndCall(store, tail[0], 30*time.Second, req)
	if err != nil {
		return err
	}
	var pinfo struct {
		ProcessID string `json:"process_id"`
	}
	if json.Unmarshal(res.Data, &pinfo) == nil && pinfo.ProcessID != "" {
		rec.ProcessID = pinfo.ProcessID
	}
	rec.Status = "running"
	return store.SaveContainer(rec)
}

func opExec(store PodStore, tail []string) error {
	cwd, env, pos, err := ocispec.ParseExecArgs(tail)
	if err != nil {
		return err
	}
	if pos < 0 || pos+1 >= len(tail) {
		return errors.New("usage: exec [options] CONTAINER_ID COMMAND [ARGS...]")
	}
	_, res, err := loadAndCall(store, tail[pos], 10*time.Minute, rpc.Request{
		Op: rpc.OpExec, Args: tail[pos+1:], Env: env, WorkingDir: cwd,
	})
	if err != nil {
		return err
	}
	_, _ = os.Stdout.WriteString(res.Stdout)
	_, _ = os.Stderr.WriteString(res.Stderr)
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
	var req rpc.Request
	if rec.Role == RoleContainer && rec.ProcessID != "" {
		req = rpc.Request{Op: rpc.OpProcessSignal, ProcessID: rec.ProcessID, Signal: sig}
	}
	if rec, _, err = loadAndCall(store, tail[0], 30*time.Second, req); err != nil {
		return err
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
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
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
