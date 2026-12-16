//go:build darwin || linux

package cli

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/hejw/basalt/internal/cluster"
	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/telemetry"
	"github.com/spf13/cobra"
)

func runClusterRole(ctx context.Context, role, path string) (retErr error) {
	stop, e := telemetry.Open(ctx, role)
	if e != nil {
		return e
	}
	defer func() { retErr = errors.Join(retErr, stop()) }()
	if role == "worker" {
		var cfg cluster.WorkerConfig
		if err := cluster.ReadConfig(path, &cfg); err != nil {
			return err
		}
		exe, err := os.Executable()
		if err != nil {
			return err
		}
		return cluster.RunWorker(ctx, cfg, exe)
	}

	var cfg cluster.ServerConfig
	if err := cluster.ReadConfig(path, &cfg); err != nil {
		return err
	}
	dsn := os.Getenv("BASALT_DATABASE_URL")
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		return err
	}
	defer db.Close()
	return cluster.RunServer(ctx, cfg, db, dsn)
}

func withSandboxSignals(parent context.Context, run func(context.Context) error) error {
	ctx, stop := signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
	defer stop()
	err := run(ctx)
	if errors.Is(err, flag.ErrHelp) || (ctx.Err() != nil && errors.Is(err, context.Canceled)) {
		return nil
	}
	return err
}

func addSandboxCommands(root *cobra.Command, stateRoot string) {
	sandbox := &cobra.Command{
		Use:   "sandbox [command] [args...]",
		Short: "Manage sandbox sessions and workspaces",
		Long:  driverUsage,
		// Keep the backend's flags and the command after exec -- intact.
		DisableFlagParsing: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
				return cmd.Help()
			}
			return withSandboxSignals(cmd.Context(), func(ctx context.Context) error {
				return sandboxDispatch(ctx, args, backendOptions(stateRoot), driver.JobIO{Stdin: cmd.InOrStdin(), Stdout: cmd.OutOrStdout(), Stderr: cmd.ErrOrStderr()})
			})
		},
	}
	root.AddCommand(sandbox)
	for _, role := range []string{"server", "worker"} {
		var config string
		service := &cobra.Command{
			Use: role, Short: "Start the cluster " + role, Args: cobra.NoArgs,
			RunE: func(cmd *cobra.Command, _ []string) error {
				if config == "" {
					return fmt.Errorf("%s requires --config FILE", cmd.CommandPath())
				}
				return withSandboxSignals(cmd.Context(), func(ctx context.Context) error {
					return runClusterRole(ctx, role, config)
				})
			},
		}
		service.Flags().StringVar(&config, "config", "", "cluster service JSON configuration file")
		root.AddCommand(service)
	}
}
