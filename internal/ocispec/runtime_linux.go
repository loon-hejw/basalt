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

// OCI uses the host's low-level runc for a prepared bundle. Preserve the
// original bundle and metadata for containerd, including its mounted rootfs.
func Runtime(args []string) error {
	engine, err := exec.LookPath("runc")
	if err != nil {
		return fmt.Errorf("OCI execution requires runc: %w", err)
	}
	index := -1
	global := []string{}
	root := "/run/basalt-oci"
	if os.Geteuid() != 0 {
		base := os.Getenv("XDG_RUNTIME_DIR")
		if !filepath.IsAbs(base) {
			return errors.New("XDG_RUNTIME_DIR is required for rootless OCI")
		}
		root = filepath.Join(base, "basalt-oci")
	}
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
				if !absolute(val) || val == "/" {
					return errors.New("invalid runtime state root")
				}
				root = filepath.Join(val, "basalt")
			} else {
				global = append(global, opt, val)
			}
		case "--systemd-cgroup", "--debug":
			global = append(global, args[i])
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
	global = append(global, "--root", filepath.Join(root, "runtime"))
	op := args[index]
	tail := args[index+1:]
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
		if err := validateExecArgs(tail); err != nil {
			return err
		}
		// exec inherits the container's user namespace, seccomp and device cgroup.
		return syscall.Exec(engine, append([]string{engine}, append(global, args[index:]...)...), os.Environ())
	}
	if op != "create" && op != "state" && op != "delete" {
		return run(args[index:])
	}
	if len(tail) == 0 || !runtimeID.MatchString(tail[len(tail)-1]) {
		return errors.New("invalid OCI container ID")
	}
	id := tail[len(tail)-1]
	bundles := filepath.Join(root, "bundles")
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
		if err = json.Unmarshal(raw, &state); err != nil {
			return err
		}
		var bundle string
		if err = storage.ReadJSON(filepath.Join(dir, "source.json"), &bundle); err != nil {
			return err
		}
		state["bundle"] = bundle
		return json.NewEncoder(os.Stdout).Encode(state)
	}
	source := "."
	var options []string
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
			if key == "--bundle" || key == "-b" {
				source = val
			} else {
				options = append(options, key, val)
			}
		case "--no-new-keyring":
			options = append(options, key)
		default:
			return fmt.Errorf("unsupported OCI create option %s", key)
		}
	}
	source, err = filepath.Abs(source)
	if err != nil {
		return err
	}
	b, _, err := Read(source)
	if err != nil {
		return err
	}
	data, err := os.ReadFile(filepath.Join(source, "config.json"))
	if err != nil {
		return err
	}
	// Decode the exact file to be passed on, including resource constraints whose
	// representation we need not translate. Validate this copy to avoid a reread.
	var checked Bundle
	if err = json.Unmarshal(data, &checked); err != nil {
		return err
	}
	if err = checked.validate(source); err != nil {
		return err
	}
	b = &checked
	var spec map[string]json.RawMessage
	if err = json.Unmarshal(data, &spec); err != nil {
		return err
	}
	var linux, process map[string]json.RawMessage
	if err = json.Unmarshal(spec["linux"], &linux); err != nil {
		return err
	}
	if err = json.Unmarshal(spec["process"], &process); err != nil {
		return err
	}
	p, err := confinedProfile(b.Linux.Seccomp)
	if err != nil {
		return err
	}
	linux["seccomp"], err = json.Marshal(p)
	if err != nil {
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
		argv := append([]string{"create", "--bundle", dir}, options...)
		err = run(append(argv, id))
	}
	if err != nil {
		return errors.Join(err, os.RemoveAll(dir))
	}
	return nil
}

func validateExecArgs(tail []string) error {
	valueFlags := []string{
		"--cwd", "--env", "-e", "--user", "-u", "--additional-gids", "-g",
		"--pid-file", "--console-socket", "--preserve-fds", "--cgroup", "--subcgroup",
	}
	for i := 0; i < len(tail); i++ {
		a := tail[i]
		if a == "--" {
			break
		}
		if !strings.HasPrefix(a, "-") {
			// Positional container ID reached; remaining args are the command inside container.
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
					return fmt.Errorf("missing value for OCI exec option %s", key)
				}
			}
			continue
		}
	}
	return nil
}
