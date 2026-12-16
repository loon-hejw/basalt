package runtime

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"strconv"

	"github.com/hejw/likedocker/internal/network"
	"github.com/hejw/likedocker/internal/policy"
	"github.com/hejw/likedocker/internal/volume"
)

// initSentinel is the hidden first argument that tells a re-exec'd process
// it is running as the in-container init, not as the normal CLI.
const initSentinel = "__init"

// ContainerSpec describes what to run inside the new namespaces.
type ContainerSpec struct {
	Policy                 *policy.Policy
	Tenant, Owner          string
	serviceUID, serviceGID int
	restricted             bool
	hostUserNS             bool
	volumeNS               *os.File
	ready                  *os.File
	ID                     string
	Context                context.Context
	Hostname               string
	Name                   string                // human-friendly container name; empty means use the id
	Image                  string                // image ref "name:tag"; empty means use the host rootfs
	Memory                 string                // memory limit like "256m"; empty means no limit
	CPU                    string                // cpu limit like "0.5" or "50%"; empty means no limit
	Detach                 bool                  // run in background and return immediately
	NetworkMode            string                // "bridge" (default), "host", "none", or "egress"
	Ports                  []network.PortMapping // host->container port forwards
	Mounts                 []volume.Mount        // volume bind mounts
	Args                   []string              // user command + args, e.g. ["/bin/sh", "-c", "echo hi"]
	Env                    []string              // explicit env overrides (highest precedence), "K=V"
	ImageEnv               []string              // env from the image config (middle precedence), "K=V"
	WorkingDir             string                // working dir inside the container (image WorkingDir or override)
	requireWorkdir         bool
	Stdin                  io.Reader
	Stdout                 io.Writer // foreground stdout; nil uses os.Stdout
	Stderr                 io.Writer // foreground stderr; nil uses os.Stderr
	Privileged             bool      // trusted local host privileges and nested cgroup access
	Capabilities           []string  // allowlisted Linux capabilities for root restricted services
}

// envSyncWait, when set on the child, tells InitMain to block on fd 3 until the
// parent has configured networking and cgroups and recorded the running state.
const (
	syncFD                 = 3
	syncReady         byte = 1
	envSyncWait            = "LIKEDOCKER_SYNC_WAIT"
	envRequireWorkdir      = "LIKEDOCKER_REQUIRE_WORKDIR"
	envHostname            = "LIKEDOCKER_HOSTNAME"
	envRootfs              = "LIKEDOCKER_ROOTFS"
	envMounts              = "LIKEDOCKER_MOUNTS"
	envImage               = "LIKEDOCKER_IMAGE_ENV"
	envExplicit            = "LIKEDOCKER_EXPLICIT_ENV"
	envWorkdir             = "LIKEDOCKER_WORKDIR"
	envPrivileged          = "LIKEDOCKER_PRIVILEGED"
	envServicePolicy       = "LIKEDOCKER_SERVICE_POLICY"
	envCapabilities        = "LIKEDOCKER_CAPABILITIES"
	envHostUserNS          = "LIKEDOCKER_HOST_USERNS"
)

// buildInitCommand prepares the re-exec command, including its namespaces,
// environment and I/O. It does not start the child.
func buildInitCommand(spec ContainerSpec, rootfs string, syncRead *os.File) *exec.Cmd {
	args := append([]string{initSentinel}, spec.Args...)
	var cmd *exec.Cmd
	if spec.Context != nil && !spec.Detach {
		cmd = exec.CommandContext(spec.Context, "/proc/self/exe", args...)
	} else {
		cmd = exec.Command("/proc/self/exe", args...)
	}
	setInitNamespaces(cmd, spec.NetworkMode == network.ModeHost)

	cmd.Stdin = spec.Stdin
	if cmd.Stdin == nil {
		cmd.Stdin = os.Stdin
	}
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if spec.Stdout != nil {
		cmd.Stdout = spec.Stdout
	}
	if spec.Stderr != nil {
		cmd.Stderr = spec.Stderr
	}

	env := []string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", envHostname + "=" + spec.Hostname}
	if value := os.Getenv("LIKEDOCKER_ROOTLESS_SERVICE"); value == "1" {
		env = append(env, "LIKEDOCKER_ROOTLESS_SERVICE=1")
	}
	if spec.Policy != nil {
		p, _ := json.Marshal(spec.Policy)
		env = append(env, envServicePolicy+"="+string(p))
	}
	if rootfs != "" {
		env = append(env, envRootfs+"="+rootfs)
	}
	if len(spec.Mounts) > 0 {
		// Mounts is []volume.Mount with only string fields, so Marshal cannot
		// fail; ignore the error rather than silently dropping the mounts.
		data, _ := json.Marshal(spec.Mounts)
		env = append(env, envMounts+"="+string(data))
	}
	if len(spec.ImageEnv) > 0 {
		data, _ := json.Marshal(spec.ImageEnv)
		env = append(env, envImage+"="+string(data))
	}
	if len(spec.Env) > 0 {
		data, _ := json.Marshal(spec.Env)
		env = append(env, envExplicit+"="+string(data))
	}
	if spec.WorkingDir != "" {
		env = append(env, envWorkdir+"="+spec.WorkingDir)
	}
	if spec.requireWorkdir {
		env = append(env, envRequireWorkdir+"=1")
	}
	if spec.restricted {
		env = append(env, "LIKEDOCKER_RESTRICTED=1", "LIKEDOCKER_SERVICE_SUBUID="+strconv.Itoa(spec.serviceUID), "LIKEDOCKER_SERVICE_SUBGID="+strconv.Itoa(spec.serviceGID))
	}
	if spec.hostUserNS {
		env = append(env, envHostUserNS+"=1")
	}
	if len(spec.Capabilities) > 0 {
		data, _ := json.Marshal(spec.Capabilities)
		env = append(env, envCapabilities+"="+string(data))
	}
	if spec.Privileged {
		env = append(env, envPrivileged+"=1")
	}
	if syncRead != nil {
		// The child inherits ExtraFiles starting at fd 3.
		cmd.ExtraFiles = []*os.File{syncRead}
		env = append(env, envSyncWait+"=1")
	}
	cmd.Env = env

	if spec.ready != nil {
		cmd.ExtraFiles = append(cmd.ExtraFiles, spec.ready)
	}
	if spec.volumeNS != nil {
		cmd.ExtraFiles = append(cmd.ExtraFiles, spec.volumeNS)
	}
	return cmd
}
