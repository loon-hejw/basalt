package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"text/tabwriter"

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

func foregroundExit(err error) error {
	var ex *exec.ExitError
	if errors.As(err, &ex) {
		if status, ok := ex.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			return exitStatus(128 + status.Signal())
		}
		return exitStatus(ex.ExitCode())
	}
	return err
}

func linuxCmd(use, short string, args cobra.PositionalArgs, runE func(*cobra.Command, []string) error) *cobra.Command {
	return &cobra.Command{Annotations: map[string]string{linuxOnly: "true"}, Use: use, Short: short, Args: args, RunE: runE}
}

func validateRunArgs(args []string, imageRef string) error {
	if len(args) == 0 && imageRef == "" {
		return errors.New("no command given and no --image to take an entrypoint from")
	}
	return nil
}

func addContainerCommands(rootCmd *cobra.Command, root string) {
	var interactive, tty, psAll, rmForce, nobody bool
	execCmd := linuxCmd("exec <id> -- COMMAND [ARG...]", "Run a command inside a running container", cobra.MinimumNArgs(2), func(cmd *cobra.Command, args []string) error {
		st := state.NewStore(root)
		if tty {
			return foregroundExit(runtime.ExecTerminal(st, args[0], args[1:], interactive, cmd.InOrStdin(), cmd.OutOrStdout()))
		}
		return foregroundExit(runtime.ExecWithIO(st, args[0], args[1:], cmd.InOrStdin(), cmd.OutOrStdout(), cmd.ErrOrStderr()))
	})
	execCmd.Flags().BoolVarP(&interactive, "interactive", "i", false, "Keep standard input open")
	execCmd.Flags().BoolVarP(&tty, "tty", "t", false, "Allocate a controlling terminal")

	psCmd := linuxCmd("ps", "List containers", nil, func(cmd *cobra.Command, _ []string) error {
		list, err := (&container.Backend{Store: state.NewStore(root)}).ListServices()
		if err != nil {
			return err
		}
		w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 3, ' ', 0)
		fmt.Fprintln(w, "CONTAINER ID\tNAME\tIMAGE\tSTATUS\tPID")
		for _, c := range list {
			if psAll || c.Status == state.StatusRunning {
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%d\n", c.ID, c.Name, c.Image, c.Status, c.PID)
			}
		}
		return w.Flush()
	})
	psCmd.Flags().BoolVarP(&psAll, "all", "a", false, "show all containers (default shows just running)")

	rmCmd := linuxCmd("rm <id>", "Remove a container (unmounts rootfs, deletes cgroup and metadata)", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
		b, err := local.Open(driver.Container, backendOptions(root))
		if err != nil {
			return err
		}
		if err := b.Remove(cmd.Context(), args[0], rmForce); err != nil {
			return err
		}
		fmt.Fprintln(cmd.OutOrStdout(), args[0])
		return nil
	})
	rmCmd.Flags().BoolVarP(&rmForce, "force", "f", false, "force removal of a running container (SIGKILL)")

	volumeCmd := linuxCmd("volume", "Manage volumes", nil, nil)
	migrateCmd := &cobra.Command{Use: "migrate <name>", Short: "Migrate a stopped legacy volume to restricted subordinate ownership", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		return runtime.MigrateVolume(cmd.Context(), root, args[0], nobody)
	}}
	migrateCmd.Flags().BoolVar(&nobody, "legacy-nobody", false, "translate legacy host owner 65534 to container root")
	volumeCmd.AddCommand(migrateCmd,
		&cobra.Command{Use: "create <name>", Short: "Create a named volume", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
			if err := volume.NewStore(root).Create(args[0]); err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), args[0])
			return nil
		}},
		&cobra.Command{Use: "ls", Short: "List volumes", RunE: func(cmd *cobra.Command, _ []string) error {
			names, err := volume.NewStore(root).List()
			if err != nil {
				return err
			}
			for _, n := range names {
				fmt.Fprintln(cmd.OutOrStdout(), n)
			}
			return nil
		}},
		&cobra.Command{Use: "rm <name>", Short: "Remove a named volume and its data", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
			if err := runtime.RemoveVolume(cmd.Context(), root, args[0]); err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), args[0])
			return nil
		}},
	)

	var runHostname, runImage, runMemory, runCPU, runName, runNetwork, runPolicy string
	var runDetach, runPrivileged bool
	var runPublish, runVolumes, runEnv, runCapAdd []string
	runCmd := linuxCmd("run [flags] -- COMMAND [ARG...]", "Run a command in a new set of namespaces", cobra.ArbitraryArgs, func(cmd *cobra.Command, args []string) error {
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
			if servicePolicy, err = policyfile.Load(runPolicy); err != nil {
				return err
			}
			if !cmd.Flags().Changed("network") {
				mode = ""
			}
		}
		if runNetwork == network.ModeEgress && servicePolicy == nil {
			if runDetach || runPrivileged || len(caps) > 0 || len(runPublish) > 0 || len(runVolumes) > 0 || cmd.Flags().Changed("hostname") || runName != "" {
				return errors.New("egress runs are foreground sandbox jobs with a private workspace")
			}
			cpus, memory, err := cgroups.SandboxLimits(runCPU, runMemory)
			if err != nil {
				return err
			}
			b, err := local.Open(driver.Container, backendOptions(root))
			if err != nil {
				return err
			}
			code, err := b.RunJob(cmd.Context(), driver.Spec{Driver: driver.Container, Mode: driver.ModeJob, Image: runImage, Args: args, Env: runEnv, Network: driver.NetEgress, Rootless: true, CPUs: cpus, MemoryMiB: memory}, driver.JobIO{Stdin: cmd.InOrStdin(), Stdout: cmd.OutOrStdout(), Stderr: cmd.ErrOrStderr()})
			if err != nil || code == 0 {
				return err
			}
			return exitStatus(code)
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
			return errors.New("port publishing requires bridge networking")
		}
		if runPrivileged && len(caps) > 0 {
			return errors.New("--cap-add cannot be combined with --privileged")
		}
		if servicePolicy != nil && (mode == network.ModeHost || isMacvlan || len(caps) > 0) {
			return errors.New("service policy does not allow host/macvlan networking or extra capabilities")
		}
		hostname := runHostname
		if mode == network.ModeHost && !cmd.Flags().Changed("hostname") {
			if h, err := os.Hostname(); err == nil && h != "" {
				hostname = h
			}
		}
		var ports []network.PortMapping
		for _, p := range runPublish {
			h, c, err := network.ParsePortMapping(p)
			if err != nil {
				return err
			}
			ports = append(ports, network.PortMapping{Host: h, Container: c})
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
		id, err := (&container.Backend{Store: state.NewStore(root)}).RunService(cmd.Context(), runtime.ContainerSpec{
			Hostname: hostname, Stdin: cmd.InOrStdin(), Stdout: cmd.OutOrStdout(), Stderr: cmd.ErrOrStderr(),
			Name: runName, Image: runImage, Memory: runMemory, CPU: runCPU, Detach: runDetach,
			NetworkMode: mode, Policy: servicePolicy, Ports: ports, Mounts: mounts, Args: args, Env: runEnv,
			Privileged: runPrivileged, Capabilities: caps,
		})
		if err == nil && runDetach {
			fmt.Fprintln(cmd.OutOrStdout(), id)
		}
		return err
	})
	f := runCmd.Flags()
	f.StringVar(&runHostname, "hostname", "basalt", "hostname inside the container")
	f.StringVar(&runImage, "image", "", "image to use as the container rootfs (name:tag); required unless --privileged uses the host rootfs")
	f.StringVar(&runPolicy, "policy", "", "apply a versioned JSON or YAML service policy")
	f.StringVar(&runMemory, "memory", "", "memory limit, e.g. 256m or 1g; empty means no limit")
	f.StringVar(&runCPU, "cpu", "", "cpu limit, e.g. 0.5 or 50%; empty means no limit")
	f.StringVar(&runName, "name", "", "assign a name to the container")
	f.BoolVarP(&runDetach, "detach", "d", false, "run container in background and print its id")
	f.StringVar(&runNetwork, "network", "bridge", "network mode: bridge, host, macvlan:<parent>,<ip>/<prefix>[,gw=<gw>], none or proxy-only egress")
	f.StringArrayVarP(&runEnv, "env", "e", nil, "set a workload environment variable (NAME=value)")
	f.StringArrayVarP(&runPublish, "publish", "p", nil, "publish a container port to the host (host:container)")
	f.StringArrayVarP(&runVolumes, "volume", "v", nil, "bind mount a volume (name:/path or /host/path:/path)")
	f.BoolVar(&runPrivileged, "privileged", false, "trusted local access to host privileges, host rootfs and nested cgroups")
	f.StringSliceVar(&runCapAdd, "cap-add", nil, "add fine-grained Linux capabilities (NET_ADMIN, NET_RAW, NET_BIND_SERVICE, SETUID, SETGID, KILL)")

	rootCmd.AddCommand(execCmd, psCmd, rmCmd, volumeCmd, runCmd,
		linuxCmd("inspect <id>", "Show a container's metadata as JSON", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
			c, err := (&container.Backend{Store: state.NewStore(root)}).InspectService(args[0])
			if err != nil {
				return err
			}
			data, err := json.MarshalIndent(c, "", "  ")
			if err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), string(data))
			return nil
		}),
		linuxCmd("stop <id>", "Stop a running container (SIGTERM, then SIGKILL)", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
			b, err := local.Open(driver.Container, backendOptions(root))
			if err != nil {
				return err
			}
			if err := b.Stop(cmd.Context(), args[0]); err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), args[0])
			return nil
		}),
		linuxCmd("logs <id>", "Show a container's output (background containers only)", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
			st := state.NewStore(root)
			if _, err := st.Load(args[0]); err != nil {
				return err
			}
			data, err := runtime.ReadLogs(st.Root, args[0])
			if err != nil {
				return err
			}
			_, err = cmd.OutOrStdout().Write(data)
			return err
		}),
	)
}
