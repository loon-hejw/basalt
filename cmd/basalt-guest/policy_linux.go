package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"

	"github.com/hejw/basalt/internal/policy"
	"github.com/hejw/basalt/internal/rpc"
)

var activePolicy atomic.Pointer[policy.Policy]

func configurePolicy(data []byte, group string) error {
	var cfg rpc.GuestPolicy
	if err := json.Unmarshal(data, &cfg); err != nil {
		return err
	}
	if cfg.Policy == nil || activePolicy.Load() != nil {
		return errors.New("guest policy already configured or empty")
	}
	if err := cfg.Policy.Normalize(); err != nil {
		return err
	}
	if len(cfg.Policy.Secrets) > 0 {
		if len(cfg.CA) == 0 {
			return errors.New("missing egress CA")
		}
		if err := os.MkdirAll(filepath.Dir(policy.GuestCA), 0755); err != nil {
			return err
		}
		if err := policy.WriteTrustBundle(policy.GuestCA, cfg.CA); err != nil {
			return err
		}
	}
	if cfg.Policy.PidsMax > 0 {
		if err := setGuestPids(group, cfg.Policy.PidsMax); err != nil {
			return err
		}
	}
	activePolicy.Store(cfg.Policy)
	return nil
}

func setGuestPids(group string, limit int) error {
	if err := os.WriteFile(filepath.Join(group, "cgroup.subtree_control"), []byte("+pids"), 0600); err != nil {
		return err
	}
	child := filepath.Join(group, "policy-workloads")
	if err := os.MkdirAll(child, 0755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(child, "pids.max"), []byte(strconv.Itoa(limit)), 0600); err != nil {
		return err
	}
	return nil
}
