package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"strconv"

	"github.com/hejw/basalt/internal/core/id"
	"github.com/hejw/basalt/internal/network"
	"github.com/hejw/basalt/internal/policy"
	"github.com/hejw/basalt/internal/volume"
)

var ErrRequiresLinux = errors.New("containers require Linux with cgroup v2. Run basalt on a Linux host, connect to it over SSH, or use a local Lima Linux VM")

func newContainerID() (string, error) { return id.New() }

const initSentinel = "__init"

type ContainerSpec struct {
	Policy                 *policy.Policy
	Tenant, Owner          string
	serviceUID, serviceGID int
	restricted, hostUserNS bool
	volumeNS, ready        *os.File
	ID                     string
	Context                context.Context
	Hostname, Name, Image  string
	Memory, CPU            string
	Detach                 bool
	NetworkMode            string
	Ports                  []network.PortMapping
	Mounts                 []volume.Mount
	Args, Env, ImageEnv    []string
	WorkingDir             string
	requireWorkdir         bool
	Stdin                  io.Reader
	Stdout, Stderr         io.Writer
	Privileged             bool
	Capabilities           []string
}

const (
	syncFD                 = 3
	syncReady         byte = 1
	envSyncWait            = "BASALT_SYNC_WAIT"
	envRequireWorkdir      = "BASALT_REQUIRE_WORKDIR"
	envHostname            = "BASALT_HOSTNAME"
	envRootfs              = "BASALT_ROOTFS"
	envMounts              = "BASALT_MOUNTS"
	envImage               = "BASALT_IMAGE_ENV"
	envExplicit            = "BASALT_EXPLICIT_ENV"
	envWorkdir             = "BASALT_WORKDIR"
	envPrivileged          = "BASALT_PRIVILEGED"
	envServicePolicy       = "BASALT_SERVICE_POLICY"
	envCapabilities        = "BASALT_CAPABILITIES"
	envHostUserNS          = "BASALT_HOST_USERNS"
)

func buildInitCommand(spec ContainerSpec, rootfs string, syncRead *os.File) *exec.Cmd {
	args := append([]string{initSentinel}, spec.Args...)
	cmd := exec.Command("/proc/self/exe", args...)
	if spec.Context != nil && !spec.Detach {
		cmd = exec.CommandContext(spec.Context, "/proc/self/exe", args...)
	}
	setInitNamespaces(cmd, spec.NetworkMode == network.ModeHost)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if spec.Stdin != nil {
		cmd.Stdin = spec.Stdin
	}
	if spec.Stdout != nil {
		cmd.Stdout = spec.Stdout
	}
	if spec.Stderr != nil {
		cmd.Stderr = spec.Stderr
	}
	env := []string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", envHostname + "=" + spec.Hostname}
	addJSON := func(key string, v any) { data, _ := json.Marshal(v); env = append(env, key+"="+string(data)) }
	if os.Getenv("BASALT_ROOTLESS_SERVICE") == "1" {
		env = append(env, "BASALT_ROOTLESS_SERVICE=1")
	}
	if spec.Policy != nil {
		addJSON(envServicePolicy, spec.Policy)
	}
	if rootfs != "" {
		env = append(env, envRootfs+"="+rootfs)
	}
	if len(spec.Mounts) > 0 {
		addJSON(envMounts, spec.Mounts)
	}
	if len(spec.ImageEnv) > 0 {
		addJSON(envImage, spec.ImageEnv)
	}
	if len(spec.Env) > 0 {
		addJSON(envExplicit, spec.Env)
	}
	if spec.WorkingDir != "" {
		env = append(env, envWorkdir+"="+spec.WorkingDir)
	}
	if spec.requireWorkdir {
		env = append(env, envRequireWorkdir+"=1")
	}
	if spec.restricted {
		env = append(env, "BASALT_RESTRICTED=1", "BASALT_SERVICE_SUBUID="+strconv.Itoa(spec.serviceUID), "BASALT_SERVICE_SUBGID="+strconv.Itoa(spec.serviceGID))
	}
	if spec.hostUserNS {
		env = append(env, envHostUserNS+"=1")
	}
	if len(spec.Capabilities) > 0 {
		addJSON(envCapabilities, spec.Capabilities)
	}
	if spec.Privileged {
		env = append(env, envPrivileged+"=1")
	}
	if syncRead != nil {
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
