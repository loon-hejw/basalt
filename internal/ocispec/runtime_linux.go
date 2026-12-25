package ocispec

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"

	"github.com/hejw/basalt/internal/core/storage"
)

var runtimeID = regexp.MustCompile("^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,127}$")

func ValidID(id string) bool { return runtimeID.MatchString(id) }

func ParseGlobalArgs(args []string, defaultRoot, rootSubdir string) (root string, global []string, opIdx int, err error) {
	root, opIdx = defaultRoot, -1
	for i := 0; i < len(args); i++ {
		opt, val, has := strings.Cut(args[i], "=")
		switch opt {
		case "--root", "--log", "--log-format", "--rootless":
			if !has {
				if i++; i == len(args) {
					return "", nil, -1, fmt.Errorf("missing %s value", opt)
				}
				val = args[i]
			}
			if opt == "--root" {
				if !absolute(val) || val == "/" {
					return "", nil, -1, errors.New("invalid runtime state root")
				}
				root = filepath.Join(val, rootSubdir)
			} else {
				global = append(global, opt, val)
			}
		case "--systemd-cgroup", "--debug":
			global = append(global, args[i])
		default:
			return root, global, i, nil
		}
	}
	return "", nil, -1, errors.New("expected OCI operation")
}

func ParseCreateArgs(tail []string) (bundleDir, pidFile string, options []string, err error) {
	bundleDir = "."
	for i := 0; i < len(tail)-1; i++ {
		key, val, inline := strings.Cut(tail[i], "=")
		switch key {
		case "--bundle", "-b", "--pid-file", "--console-socket", "--preserve-fds":
			if !inline {
				if i++; i >= len(tail)-1 {
					return "", "", nil, fmt.Errorf("missing %s value", key)
				}
				val = tail[i]
			}
			if key == "--bundle" || key == "-b" {
				bundleDir = val
			} else {
				if key == "--pid-file" {
					pidFile = val
				}
				options = append(options, key, val)
			}
		case "--no-new-keyring":
			options = append(options, key)
		default:
			return "", "", nil, fmt.Errorf("unsupported OCI create option %s", key)
		}
	}
	return bundleDir, pidFile, options, nil
}

func ParseExecArgs(tail []string) (cwd string, env []string, pos int, err error) {
	valueFlags := []string{"--cwd", "--env", "-e", "--user", "-u", "--additional-gids", "-g", "--pid-file", "--console-socket", "--preserve-fds", "--cgroup", "--subcgroup"}
	for i := 0; i < len(tail); i++ {
		a := tail[i]
		if a == "--" {
			return cwd, env, i + 1, nil
		}
		if !strings.HasPrefix(a, "-") {
			return cwd, env, i, nil
		}
		key, val, hasVal := strings.Cut(a, "=")
		switch key {
		case "--privileged", "--cap", "-p", "--process", "--apparmor", "--process-label":
			return "", nil, -1, fmt.Errorf("OCI exec option %s is not allowed", key)
		case "--no-new-privs":
			if hasVal && val == "false" {
				return "", nil, -1, errors.New("OCI exec cannot disable no-new-privs")
			}
		default:
			if slices.Contains(valueFlags, key) {
				if !hasVal {
					if i++; i >= len(tail) {
						return "", nil, -1, fmt.Errorf("missing value for OCI exec option %s", key)
					}
					val = tail[i]
				}
				if key == "--cwd" {
					cwd = val
				} else if key == "--env" || key == "-e" {
					env = append(env, val)
				}
			}
		}
	}
	return cwd, env, -1, nil
}

func Runtime(args []string) error {
	engine, err := exec.LookPath("runc")
	if err != nil {
		return fmt.Errorf("OCI execution requires runc: %w", err)
	}
	defaultRoot := "/run/basalt-oci"
	if os.Geteuid() != 0 {
		base := os.Getenv("XDG_RUNTIME_DIR")
		if !filepath.IsAbs(base) {
			return errors.New("XDG_RUNTIME_DIR is required for rootless OCI")
		}
		defaultRoot = filepath.Join(base, "basalt-oci")
	}
	root, global, index, err := ParseGlobalArgs(args, defaultRoot, "basalt")
	if err != nil {
		return err
	}
	if err := storage.PrivateDirectory(root); err != nil {
		return err
	}
	global = append(global, "--root", filepath.Join(root, "runtime"))
	op, tail := args[index], args[index+1:]
	run := func(argv []string) error {
		cmd := exec.Command(engine, append(global, argv...)...)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
		return cmd.Run()
	}
	if op == "features" || op == "--version" || op == "list" {
		return run(args[index:])
	}
	if !slices.Contains([]string{"create", "start", "state", "kill", "delete", "exec", "ps", "events", "pause", "resume"}, op) {
		return fmt.Errorf("unsupported OCI operation %q", op)
	}
	if op == "exec" {
		if _, _, _, err := ParseExecArgs(tail); err != nil {
			return err
		}
		return syscall.Exec(engine, append([]string{engine}, append(global, args[index:]...)...), os.Environ())
	}
	if op != "create" && op != "state" && op != "delete" {
		return run(args[index:])
	}
	if len(tail) == 0 || !ValidID(tail[len(tail)-1]) {
		return errors.New("invalid OCI container ID")
	}
	id, bundles := tail[len(tail)-1], filepath.Join(root, "bundles")
	if err := storage.PrivateDirectory(bundles); err != nil {
		return err
	}
	dir := filepath.Join(bundles, id)
	switch op {
	case "delete":
		if err := run(args[index:]); err != nil {
			return err
		}
		return os.RemoveAll(dir)
	case "state":
		cmd := exec.Command(engine, append(global, "state", id)...)
		cmd.Stderr = os.Stderr
		raw, err := cmd.Output()
		if err != nil {
			return err
		}
		var state map[string]any
		var bundle string
		if err = errors.Join(json.Unmarshal(raw, &state), storage.ReadJSON(filepath.Join(dir, "source.json"), &bundle)); err != nil {
			return err
		}
		state["bundle"] = bundle
		return json.NewEncoder(os.Stdout).Encode(state)
	}
	source, _, options, err := ParseCreateArgs(tail)
	if err == nil {
		source, err = filepath.Abs(source)
	}
	if err != nil {
		return err
	}
	b, data, err := readBundle(source)
	if err != nil {
		return err
	}
	var spec, linux, process map[string]json.RawMessage
	if err = json.Unmarshal(data, &spec); err == nil {
		err = errors.Join(json.Unmarshal(spec["linux"], &linux), json.Unmarshal(spec["process"], &process))
	}
	if err != nil {
		return err
	}
	p, err := confinedProfile(b.Linux.Seccomp)
	if err != nil {
		return err
	}
	if linux["seccomp"], err = json.Marshal(p); err != nil {
		return err
	}
	process["noNewPrivileges"] = json.RawMessage("true")
	spec["linux"], _ = json.Marshal(linux)
	spec["process"], _ = json.Marshal(process)
	spec["root"], _ = json.Marshal(b.Root)
	var encoded bytes.Buffer
	if err = json.NewEncoder(&encoded).Encode(spec); err != nil {
		return err
	}
	if err = os.Mkdir(dir, 0700); err != nil {
		return err
	}
	if err = os.WriteFile(filepath.Join(dir, "config.json"), encoded.Bytes(), 0600); err == nil {
		err = storage.WriteJSON(filepath.Join(dir, "source.json"), source, 0700, 0600)
	}
	if err == nil {
		err = run(append(append([]string{"create", "--bundle", dir}, options...), id))
	}
	if err != nil {
		return errors.Join(err, os.RemoveAll(dir))
	}
	return nil
}
