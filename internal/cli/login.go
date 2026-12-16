package cli

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/hejw/basalt/internal/auth"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

func addLoginCommands(rootCmd *cobra.Command, root string) {
	var (
		loginUsername string
		loginPassword string
	)

	loginCmd := &cobra.Command{
		Use:   "login <registry>",
		Short: "Store credentials for a registry",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			registry := args[0]
			user := loginUsername
			pass := loginPassword

			reader := bufio.NewReader(cmd.InOrStdin())
			if user == "" {
				fmt.Fprint(cmd.OutOrStdout(), "Username: ")
				line, err := reader.ReadString('\n')
				if err != nil {
					return fmt.Errorf("read username: %w", err)
				}
				user = strings.TrimSpace(line)
			}
			if pass == "" {
				fmt.Fprint(cmd.OutOrStdout(), "Password: ")
				var b []byte
				var err error
				if input, ok := cmd.InOrStdin().(*os.File); ok && term.IsTerminal(int(input.Fd())) {
					b, err = term.ReadPassword(int(input.Fd()))
				} else {
					var line string
					line, err = reader.ReadString('\n')
					if err == io.EOF && line != "" {
						err = nil
					}
					b = []byte(strings.TrimRight(line, "\r\n"))
				}
				fmt.Fprintln(cmd.OutOrStdout())
				if err != nil {
					return fmt.Errorf("read password: %w", err)
				}
				pass = string(b)
			}
			if err := auth.Save(auth.DefaultPath(), registry, auth.Credentials{Username: user, Password: pass}); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Saved credentials for %s\n", registry)
			return nil
		},
	}

	logoutCmd := &cobra.Command{
		Use:   "logout <registry>",
		Short: "Remove stored credentials for a registry",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := auth.Remove(auth.DefaultPath(), args[0]); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Removed credentials for %s\n", args[0])
			return nil
		},
	}

	loginCmd.Flags().StringVarP(&loginUsername, "username", "u", "", "username (skips prompt)")
	loginCmd.Flags().StringVarP(&loginPassword, "password", "p", "", "password (skips prompt)")
	rootCmd.AddCommand(loginCmd)
	rootCmd.AddCommand(logoutCmd)
}
