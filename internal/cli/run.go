package cli

import (
	"fmt"
	"os"

	"github.com/hejw/basalt/internal/cgroups"
	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/driver/container"
	"github.com/hejw/basalt/internal/driver/local"
	"github.com/hejw/basalt/internal/network"
	"github.com/hejw/basalt/internal/policy"
	"github.com/hejw/basalt/internal/policyfile"
	"github.com/hejw/basalt/internal/runtime"
	"github.com/hejw/basalt/internal/state"
	"github.com/hejw/basalt/internal/volume"
	"github.com/spf13/cobra"
)

// validateRunArgs rejects the one impossible combination: no command and no
// image to take an entrypoint from. With an image, an empty command falls back
// to the image's entrypoint+cmd (applied in runtime.Run).
func validateRunArgs(args []string, imageRef string) error {
	if len(args) == 0 && imageRef == "" {
		return fmt.Errorf("no command given and no --image to take an entrypoint from")
	}
	return nil
}

func addRunCommands(rootCmd *cobra.Command, root string) {
	var (
		runHostname   string
		runImage      string
		runMemory     string
		runCPU        string
		runName       string
		runDetach     bool
		runNetwork    string
		runPublish    []string
		runVolumes    []string
		runEnv        []string
		runPrivileged bool
		runCapAdd     []string
		runPolicy     string
	)

	runCmd := &cobra.Command{
		Annotations: map[string]string{linuxOnly: "true"},
		Use:         "run [flags] -- COMMAND [ARG...]",
		Short:       "Run a command in a new set of namespaces",
		Args:        cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := validateRunArgs(args, runImage); err != nil {
				return err
			}
			caps, err := policy.NormalizeCapabilities(runCapAdd)
			if err != nil {
				return err
			}
			var servicePolicy *policy.Policy
			mode := runNetwork
			if runPolicy != "" {
				p, err := policyfile.Load(runPolicy)
				if err != nil {
					return err
				}
				servicePolicy = p
				if !cmd.Flags().Changed("network") {
					mode = ""
				}
			}
			if runNetwork == network.ModeEgress && servicePolicy == nil {
				if runDetach || runPrivileged || len(caps) > 0 || len(runPublish) > 0 || len(runVolumes) > 0 || cmd.Flags().Changed("hostname") || runName != "" {
					return fmt.Errorf("egress runs are foreground sandbox jobs with a private workspace")
				}
				cpus, memory, err := cgroups.SandboxLimits(runCPU, runMemory)
				if err != nil {
					return err
				}
				b, err := local.Open(driver.Container, backendOptions(root))
				if err != nil {
					return err
				}
				spec := driver.Spec{Driver: driver.Container, Mode: driver.ModeJob, Image: runImage, Args: args, Env: runEnv, Network: driver.NetEgress, Rootless: true, CPUs: cpus, MemoryMiB: memory}
				code, err := b.RunJob(cmd.Context(), spec, driver.JobIO{Stdin: cmd.InOrStdin(), Stdout: cmd.OutOrStdout(), Stderr: cmd.ErrOrStderr()})
				if err != nil {
					return err
				}
				if code != 0 {
					return exitStatus(code)
				}
				return nil
			}
			isMacvlan := network.IsMacvlanMode(mode)
			if isMacvlan {
				if _, _, err := network.ParseMacvlanMode(mode); err != nil {
					return err
				}
			}
			if mode != "" && mode != network.ModeNone && mode != network.ModeBridge && mode != network.ModeHost && mode != network.ModeEgress && !isMacvlan {
				return fmt.Errorf("unknown network mode %q", runNetwork)
			}
			if (mode == network.ModeHost || isMacvlan) && len(runPublish) > 0 {
				return fmt.Errorf("port publishing requires bridge networking")
			}
			if runPrivileged && len(caps) > 0 {
				return fmt.Errorf("--cap-add cannot be combined with --privileged")
			}
			if servicePolicy != nil && (mode == network.ModeHost || isMacvlan || len(caps) > 0) {
				return fmt.Errorf("service policy does not allow host/macvlan networking or extra capabilities")
			}
			hostname := runHostname
			if mode == network.ModeHost && !cmd.Flags().Changed("hostname") {
				if h, err := os.Hostname(); err == nil && h != "" {
					hostname = h
				}
			}
			var ports []network.PortMapping
			for _, p := range runPublish {
				host, ctr, err := network.ParsePortMapping(p)
				if err != nil {
					return err
				}
				ports = append(ports, network.PortMapping{Host: host, Container: ctr})
			}
			var mounts []volume.Mount
			vs := volume.NewStore(root)
			for _, v := range runVolumes {
				m, err := vs.Resolve(v)
				if err != nil {
					return err
				}
				mounts = append(mounts, m)
			}
			spec := runtime.ContainerSpec{
				Hostname: hostname,
				Stdin:    cmd.InOrStdin(), Stdout: cmd.OutOrStdout(), Stderr: cmd.ErrOrStderr(),
				Name:         runName,
				Image:        runImage,
				Memory:       runMemory,
				CPU:          runCPU,
				Detach:       runDetach,
				NetworkMode:  mode,
				Policy:       servicePolicy,
				Ports:        ports,
				Mounts:       mounts,
				Args:         args,
				Env:          runEnv,
				Privileged:   runPrivileged,
				Capabilities: caps,
			}
			services := container.Backend{Store: state.NewStore(root)}
			id, err := services.RunService(cmd.Context(), spec)
			if err != nil {
				return err
			}
			if runDetach {
				// Print the container id like docker does for detached runs.
				fmt.Fprintln(cmd.OutOrStdout(), id)
			}
			return nil
		},
	}

	runCmd.Flags().StringVar(&runHostname, "hostname", "basalt", "hostname inside the container")
	runCmd.Flags().StringVar(&runImage, "image", "", "image to use as the container rootfs (name:tag); required unless --privileged uses the host rootfs")
	runCmd.Flags().StringVar(&runPolicy, "policy", "", "apply a versioned JSON or YAML service policy")
	runCmd.Flags().StringVar(&runMemory, "memory", "", "memory limit, e.g. 256m or 1g; empty means no limit")
	runCmd.Flags().StringVar(&runCPU, "cpu", "", "cpu limit, e.g. 0.5 or 50%; empty means no limit")
	runCmd.Flags().StringVar(&runName, "name", "", "assign a name to the container")
	runCmd.Flags().BoolVarP(&runDetach, "detach", "d", false, "run container in background and print its id")
	runCmd.Flags().StringVar(&runNetwork, "network", "bridge", "network mode: bridge, host, macvlan:<parent>,<ip>/<prefix>[,gw=<gw>], none or proxy-only egress")
	runCmd.Flags().StringArrayVarP(&runEnv, "env", "e", nil, "set a workload environment variable (NAME=value)")
	runCmd.Flags().StringArrayVarP(&runPublish, "publish", "p", nil, "publish a container port to the host (host:container)")
	runCmd.Flags().StringArrayVarP(&runVolumes, "volume", "v", nil, "bind mount a volume (name:/path or /host/path:/path)")
	runCmd.Flags().BoolVar(&runPrivileged, "privileged", false, "trusted local access to host privileges, host rootfs and nested cgroups")
	runCmd.Flags().StringSliceVar(&runCapAdd, "cap-add", nil, "add fine-grained Linux capabilities (NET_ADMIN, NET_RAW, NET_BIND_SERVICE, SETUID, SETGID, KILL)")
	rootCmd.AddCommand(runCmd)
}
