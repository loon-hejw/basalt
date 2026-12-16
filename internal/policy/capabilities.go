package policy

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

// allowedCapabilities defines the exact fine-grained Linux capabilities that
// may be granted to a local root classic service container via --cap-add.
// High-risk capabilities (SYS_ADMIN, SYS_PTRACE, SYS_MODULE, BPF, ALL, etc.)
// are intentionally excluded; trusted full-host access requires --privileged.
var allowedCapabilities = []string{
	"CAP_KILL",
	"CAP_NET_ADMIN",
	"CAP_NET_BIND_SERVICE",
	"CAP_NET_RAW",
	"CAP_SETGID",
	"CAP_SETUID",
}

// AllowedCapabilities returns a sorted copy of the supported fine-grained
// capability names.
func AllowedCapabilities() []string {
	return slices.Clone(allowedCapabilities)
}

// NormalizeCapabilities validates, canonicalizes (uppercase with CAP_ prefix),
// deduplicates, and sorts a list of requested Linux capabilities. Each input
// entry may contain comma-separated capability names.
func NormalizeCapabilities(raw []string) ([]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var out []string
	for _, entry := range raw {
		if strings.TrimSpace(entry) == "" {
			return nil, errors.New("invalid empty Linux capability")
		}
		for part := range strings.SplitSeq(entry, ",") {
			token := strings.ToUpper(strings.TrimSpace(part))
			if token == "" {
				return nil, errors.New("invalid empty Linux capability")
			}
			if !strings.HasPrefix(token, "CAP_") {
				token = "CAP_" + token
			}
			if !slices.Contains(allowedCapabilities, token) {
				return nil, fmt.Errorf("unsupported Linux capability %q (allowed: %s)", token, strings.Join(allowedCapabilities, ", "))
			}
			out = append(out, token)
		}
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}
