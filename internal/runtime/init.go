package runtime

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/hejw/basalt/internal/volume"
)

// IsInitProcess reports whether this process was re-exec'd as the in-container
// init (i.e. argv[1] == "__init").
func IsInitProcess(argv []string) bool {
	return len(argv) >= 2 && argv[1] == initSentinel
}

// parseInitArgs extracts the user command (and its args) from the re-exec'd
// argv: everything after the "__init" sentinel.
func parseInitArgs(argv []string) ([]string, error) {
	if len(argv) < 3 {
		return nil, errors.New("no command specified for container init")
	}
	return argv[2:], nil
}

// mergeEnv layers environment slices ("K=V") with later layers overriding
// earlier ones by key, preserving first-seen order. Any BASALT_-prefixed
// variable is dropped so basalt's internal control vars never leak into the
// user process. Precedence (low to high) is the order the layers are passed:
// host < image < explicit.
func mergeEnv(layers ...[]string) []string {
	idx := map[string]int{}
	var vals []string
	for _, layer := range layers {
		for _, kv := range layer {
			eq := strings.IndexByte(kv, '=')
			if eq < 0 {
				continue
			}
			k := kv[:eq]
			if strings.HasPrefix(k, "BASALT_") {
				continue
			}
			if i, ok := idx[k]; ok {
				vals[i] = kv
			} else {
				idx[k] = len(vals)
				vals = append(vals, kv)
			}
		}
	}
	return vals
}

// decodeEnvJSON decodes a JSON array of "K=V" strings; empty/invalid -> nil.
func decodeEnvJSON(s string) []string {
	if s == "" {
		return nil
	}
	var v []string
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		return nil
	}
	return v
}

// parseMountsEnv decodes the BASALT_MOUNTS env var (a JSON array of volume
// mounts) passed by the parent. An empty/unset value means no volumes.
func parseMountsEnv() ([]volume.Mount, error) {
	raw := os.Getenv(envMounts)
	if raw == "" {
		return nil, nil
	}
	var mounts []volume.Mount
	if err := json.Unmarshal([]byte(raw), &mounts); err != nil {
		return nil, fmt.Errorf("parse mounts: %w", err)
	}
	return mounts, nil
}

func waitForParent(r io.Reader) error {
	var message [1]byte
	if _, err := io.ReadFull(r, message[:]); err != nil {
		return fmt.Errorf("wait for container setup: %w", err)
	}
	if message[0] != syncReady {
		return fmt.Errorf("invalid container setup signal")
	}
	return nil
}
