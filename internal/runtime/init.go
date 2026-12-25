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

func IsInitProcess(argv []string) bool { return len(argv) >= 2 && argv[1] == initSentinel }

func parseInitArgs(argv []string) ([]string, error) {
	if len(argv) < 3 {
		return nil, errors.New("no command specified for container init")
	}
	return argv[2:], nil
}

func mergeEnv(layers ...[]string) []string {
	idx := map[string]int{}
	var vals []string
	for _, layer := range layers {
		for _, kv := range layer {
			k, _, ok := strings.Cut(kv, "=")
			if !ok || strings.HasPrefix(k, "BASALT_") {
				continue
			}
			if i, seen := idx[k]; seen {
				vals[i] = kv
			} else {
				idx[k] = len(vals)
				vals = append(vals, kv)
			}
		}
	}
	return vals
}

func decodeEnvJSON(s string) []string {
	var v []string
	if s != "" {
		_ = json.Unmarshal([]byte(s), &v)
	}
	return v
}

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
