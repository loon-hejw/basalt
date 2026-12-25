package network

import (
	"errors"
	"fmt"
	"os/exec"
	"strings"
)

func runIPTables(verb string, args []string) (string, error) {
	out, err := exec.Command("iptables", withVerb(verb, args)...).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func iptablesEnsure(args []string) error {
	out, err := runIPTables("-C", args)
	if err == nil {
		return nil
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 {
		return fmt.Errorf("iptables -C %v: %w (%s)", args, err, out)
	}
	if out, err = runIPTables("-A", args); err != nil {
		return fmt.Errorf("iptables -A %v: %w (%s)", args, err, out)
	}
	return nil
}

func iptablesDelete(args []string) error {
	if out, err := runIPTables("-D", args); err != nil && !strings.Contains(out, "Bad rule") && !strings.Contains(out, "does a matching rule exist") {
		return fmt.Errorf("delete iptables rule: %w (%s)", err, out)
	}
	return nil
}

func EnsureMasquerade() error { return iptablesEnsure(masqueradeRuleArgs()) }
func AddPortMapping(hostPort int, containerIP string, containerPort int) error {
	return iptablesEnsure(dnatRuleArgs(hostPort, containerIP, containerPort))
}
func RemovePortMapping(hostPort int, containerIP string, containerPort int) error {
	return iptablesDelete(dnatRuleArgs(hostPort, containerIP, containerPort))
}
