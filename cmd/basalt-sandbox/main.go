package main

import "github.com/hejw/basalt/internal/cli"

func main() { cli.RunWithInit(cli.NewSandboxRootCommand) }
