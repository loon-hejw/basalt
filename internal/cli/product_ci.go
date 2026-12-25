package cli

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"

	"github.com/spf13/cobra"
)

var ciPipelineTemplates = map[string]string{
	"go": `cache_project: go-app
context: .
stages:
  - name: test
    image: golang:1.25
    cache_mounts:
      - {tool: gomod, mode: locked, lockfile: go.sum}
    steps:
      - go test ./...
`,
	"python": `cache_project: python-app
context: .
stages:
  - name: test
    image: python:3.12-slim
    cache_mounts:
      - {tool: pip, mode: locked, lockfile: requirements.txt}
    steps:
      - pip install -r requirements.txt
      - pytest -q
`,
	"node": `cache_project: node-app
context: .
stages:
  - name: test
    image: node:22-slim
    cache_mounts:
      - {tool: npm, mode: locked, lockfile: package-lock.json}
    steps:
      - npm ci --no-audit --no-fund
      - npm test
`,
	"java": `cache_project: java-app
context: .
stages:
  - name: test
    image: maven:3.9-eclipse-temurin-21
    steps:
      - mvn -B test
`,
}

// NewCIRootCommand builds the focused CLI for the Basalt CI product (Pipeline Runner + Container Engine).
func NewCIRootCommand(root string) *cobra.Command {
	ciCmd := &cobra.Command{
		Use:           "basalt-ci",
		Short:         "Basalt CI — Engineering CI/CD Pipeline Runner & Container Engine",
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	configurePlatform(ciCmd)
	configureClassic(ciCmd, root)

	// Top-level pipeline commands: run, ls, inspect, logs
	ciCmd.AddCommand(newPipelineSubcommands(root)...)

	// init command
	var lang, out string
	var force bool
	initCmd := &cobra.Command{
		Use:   "init",
		Short: "Scaffold a starter pipeline.yaml with dependency caches",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			body, ok := ciPipelineTemplates[lang]
			if !ok {
				return fmt.Errorf("unsupported --lang %q (expected go, python, node, or java)", lang)
			}
			if !force {
				if _, err := os.Stat(out); err == nil {
					return fmt.Errorf("%s already exists (use --force to overwrite)", out)
				}
			}
			if err := os.MkdirAll(filepath.Dir(out), 0755); err != nil {
				return err
			}
			if err := os.WriteFile(out, []byte(body), 0644); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Created %s (%s template)\nNext:\n  basalt-ci run %s\n", out, lang, out)
			return nil
		},
	}
	initCmd.Flags().StringVar(&lang, "lang", "go", "pipeline template language (go, python, node, java)")
	initCmd.Flags().StringVar(&out, "out", "pipeline.yaml", "output pipeline file path")
	initCmd.Flags().BoolVar(&force, "force", false, "overwrite existing pipeline file")
	ciCmd.AddCommand(initCmd)

	// container domain
	containerCmd := &cobra.Command{
		Use:   "container",
		Short: "Run and manage restricted OCI containers and volumes",
	}
	addContainerCommands(containerCmd, root)
	ciCmd.AddCommand(containerCmd)

	// registry / image domain
	registryCmd := &cobra.Command{
		Use:   "registry",
		Short: "Pull, list, remove OCI images and manage registry credentials",
	}
	addImageCommands(registryCmd, root)
	ciCmd.AddCommand(registryCmd)

	// doctor command
	ciCmd.AddCommand(&cobra.Command{
		Use:   "doctor",
		Short: "Check host readiness for running Basalt CI pipelines and containers",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			w := cmd.OutOrStdout()
			fmt.Fprintf(w, "Basalt CI Host Doctor (%s/%s)\n", runtime.GOOS, runtime.GOARCH)
			check := func(name string, ok bool, detail string) {
				tag := "OK  "
				if !ok {
					tag = "WARN"
				}
				fmt.Fprintf(w, "  [%s] %-18s %s\n", tag, name, detail)
			}
			if runtime.GOOS == "linux" {
				_, cgErr := os.Stat("/sys/fs/cgroup/cgroup.controllers")
				check("cgroup v2", cgErr == nil, "/sys/fs/cgroup/cgroup.controllers")
				_, nsPath := exec.LookPath("nsenter")
				check("nsenter", nsPath == nil, "required for exec into restricted containers")
				_, subuidErr := os.Stat("/etc/subuid")
				check("/etc/subuid", subuidErr == nil, "UID delegation for restricted services")
				_, kvmErr := os.Stat("/dev/kvm")
				check("/dev/kvm", kvmErr == nil, "optional (enables --driver microvm)")
			} else {
				_, sbErr := exec.LookPath("sandbox-exec")
				check("Seatbelt", sbErr == nil, "local native pipeline stages on macOS")
				check("Remote cluster", true, "use --server https://... for Linux container/microvm stages")
			}
			return nil
		},
	})

	return ciCmd
}
