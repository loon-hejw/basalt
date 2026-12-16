package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/hejw/basalt/internal/cluster"
	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/driver/local"
	"github.com/hejw/basalt/internal/pipeline"
	"github.com/hejw/basalt/internal/policy"
	"github.com/hejw/basalt/internal/policyfile"
	ctr "github.com/hejw/basalt/internal/runtime"
	"github.com/hejw/basalt/internal/state"
	"github.com/spf13/cobra"
)

func addPipelineCommands(rootCmd *cobra.Command, root string) {
	var (
		pipelineDriver, pipelineStorage, pipelineNetwork, server string
		clusterTLS                                               cluster.TLSFiles
		pipelineContext, policyPath                              string
		pipelineKeepWorkspace                                    bool
	)

	pipelineCmd := &cobra.Command{

		Use:   "pipeline",
		Short: "Run CI pipelines",
	}

	pipelineRunCmd := &cobra.Command{
		Use:   "run <file.yaml>",
		Short: "Run a pipeline defined in a YAML file",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if server == "" && runtime.GOOS != "linux" && pipelineDriver == driver.Container {
				return ctr.ErrRequiresLinux
			}
			if pipelineNetwork != "none" && pipelineNetwork != "egress" {
				return fmt.Errorf("unsupported pipeline network %q", pipelineNetwork)
			}
			yamlPath := args[0]
			data, err := os.ReadFile(yamlPath)
			if err != nil {
				return err
			}
			p, err := pipeline.Parse(data)
			if err != nil {
				return err
			}
			absYaml, err := filepath.Abs(yamlPath)
			if err != nil {
				return err
			}
			p.Context = pipeline.ResolveContext(filepath.Dir(absYaml), pipelineContext, p.Context)
			opts := backendOptions(root)
			base, err := opts.Root()
			if err != nil {
				return err
			}
			var backend driver.JobRunner
			if server != "" {
				remote, err := cluster.OpenRemote(pipelineDriver, server, os.Getenv("BASALT_TOKEN"), clusterTLS)
				if err != nil {
					return err
				}
				defer remote.Close()
				backend = remote
			} else {
				backend, err = local.Open(pipelineDriver, opts)
				if err != nil {
					return err
				}
			}
			e := pipeline.NewExecutor(state.NewStore(base), cmd.OutOrStdout(), cmd.ErrOrStderr())
			e.Backend = backend
			e.Storage = pipelineStorage
			e.Network = driver.NetworkPolicy(pipelineNetwork)
			if p.Policy != "" {
				name := p.Policy
				if !filepath.IsAbs(name) {
					name = filepath.Join(filepath.Dir(absYaml), name)
				}
				e.Policy, err = policyfile.Load(name)
				if err != nil {
					return err
				}
			}
			if policyPath != "" {
				explicit, err := policyfile.Load(policyPath)
				if err != nil {
					return err
				}
				if e.Policy == nil {
					e.Policy = explicit
				} else {
					e.Policy, err = policy.Restrict(e.Policy, explicit)
					if err != nil {
						return err
					}
				}
			}
			if e.Policy != nil && !cmd.Flags().Changed("network") {
				e.Network = ""
			}
			ctx, cancel := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer cancel()
			return e.ExecuteContext(ctx, p, pipelineKeepWorkspace)
		},
	}

	pipelineLsCmd := &cobra.Command{
		Use:   "ls",
		Short: "List pipeline runs",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			base, err := backendOptions(root).Root()
			if err != nil {
				return err
			}
			st := state.NewStore(base)
			runs, err := pipeline.ListRuns(st.Root)
			if err != nil {
				return err
			}
			w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 2, 2, ' ', 0)
			fmt.Fprintln(w, "RUN ID\tSTATUS\tSTAGES\tCREATED")
			for _, r := range runs {
				fmt.Fprintf(w, "%s\t%s\t%d\t%s\n", r.RunID, r.Status, len(r.Stages), r.CreatedAt.Format(time.RFC3339))
			}
			return w.Flush()
		},
	}

	pipelineInspectCmd := &cobra.Command{
		Use:   "inspect <run-id>",
		Short: "Show a pipeline run record as JSON",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			base, err := backendOptions(root).Root()
			if err != nil {
				return err
			}
			st := state.NewStore(base)
			rec, err := pipeline.LoadRun(st.Root, args[0])
			if err != nil {
				return err
			}
			data, err := json.MarshalIndent(rec, "", "  ")
			if err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), string(data))
			return nil
		},
	}

	pipelineLogsCmd := &cobra.Command{
		Use:   "logs <run-id> [stage]",
		Short: "Show a pipeline run's per-stage logs",
		Args:  cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			base, err := backendOptions(root).Root()
			if err != nil {
				return err
			}
			st := state.NewStore(base)
			rec, err := pipeline.LoadRun(st.Root, args[0])
			if err != nil {
				return err
			}
			filter := ""
			if len(args) == 2 {
				filter = args[1]
			}
			matched := false
			for _, s := range rec.Stages {
				if filter != "" && s.Name != filter {
					continue
				}
				matched = true
				fmt.Fprintf(cmd.OutOrStdout(), "=== stage: %s ===\n", s.Name)
				data, err := pipeline.ReadStageLog(st.Root, rec.RunID, s.LogFile)
				if err != nil {
					return err
				}
				if len(data) == 0 {
					fmt.Fprintln(cmd.OutOrStdout(), "(no log captured)")
					continue
				}
				if _, err := cmd.OutOrStdout().Write(data); err != nil {
					return err
				}
			}
			if filter != "" && !matched {
				return fmt.Errorf("no stage %q in run %s", filter, args[0])
			}
			return nil
		},
	}

	pipelineRunCmd.Flags().StringVar(&policyPath, "policy", "", "versioned JSON or YAML sandbox policy")
	pipelineRunCmd.Flags().StringVar(&server, "server", "", "HTTPS cluster controller for remote stages")
	pipelineRunCmd.Flags().StringVar(&clusterTLS.CA, "ca", "", "trusted cluster CA file")
	pipelineRunCmd.Flags().StringVar(&clusterTLS.Cert, "cert", "", "optional cluster client certificate")
	pipelineRunCmd.Flags().StringVar(&clusterTLS.Key, "key", "", "private key for the client certificate")
	pipelineRunCmd.Flags().StringVar(&pipelineNetwork, "network", "none", "network policy (none or egress)")
	pipelineRunCmd.Flags().StringVar(&pipelineDriver, "driver", driver.Container, "execution backend (container, microvm or native)")
	pipelineRunCmd.Flags().StringVar(&pipelineStorage, "storage", "", "sandbox storage profile")
	pipelineRunCmd.Flags().StringVar(&pipelineContext, "context", "", "host source dir copied into the workspace (overrides the yaml context: field)")
	pipelineRunCmd.Flags().BoolVar(&pipelineKeepWorkspace, "keep-workspace", false, "keep the run's workspace dir after finishing (default removes it, keeping only run.json and logs/)")
	pipelineCmd.AddCommand(pipelineRunCmd, pipelineLsCmd, pipelineInspectCmd, pipelineLogsCmd)
	rootCmd.AddCommand(pipelineCmd)
}
