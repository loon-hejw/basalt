package cluster

import (
	"net/url"
	"os"
	"time"

	"github.com/hejw/basalt/internal/policy"
	"github.com/hejw/basalt/internal/preview"
)

const controllerName = "basalt-server"
const heartbeatEvery = 5 * time.Second
const offlineAfter = 20 * time.Second

type TLSFiles struct {
	Cert string `json:"cert"`
	Key  string `json:"key"`
	CA   string `json:"ca"`
}

type Limits struct {
	User        int `json:"per_user"`
	Tenant      int `json:"per_tenant"`
	Queue       int `json:"queue"`
	IdleSeconds int `json:"idle_seconds"`
	MaxGPUs     int `json:"max_gpus,omitempty"`
}

type ServerConfig struct {
	Preview         *preview.Config            `json:"preview,omitempty"`
	Templates       map[string]SandboxTemplate `json:"templates,omitempty"`
	WarmPools       map[string]SandboxWarmPool `json:"warm_pools,omitempty"`
	PolicyCeiling   *policy.Policy             `json:"policy_ceiling,omitempty"`
	Listen          string                     `json:"listen"`
	TLS             TLSFiles                   `json:"tls"`
	Workers         map[string]string          `json:"workers"`
	Credentials     map[string]Principal       `json:"credentials"`
	IdentityProxies []string                   `json:"identity_proxies"`
	Limits          Limits                     `json:"limits"`
}

type WorkerConfig struct {
	Drivers    []string `json:"drivers,omitempty"`
	StateRoot  string   `json:"state_root,omitempty"`
	Bundle     string   `json:"bundle,omitempty"`
	VMConfig   string   `json:"vm_config,omitempty"`
	ID         string   `json:"id"`
	Listen     string   `json:"listen"`
	Server     string   `json:"server"`
	TLS        TLSFiles `json:"tls"`
	CPUs       int      `json:"cpus"`
	Memory     int      `json:"memory_mib"`
	StartSlots int      `json:"start_slots"`
}

func ReadConfig(path string, out any) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return decode(f, out)
}

func endpoint(s string) bool {
	u, err := url.Parse(s)
	return err == nil && u.Scheme == "https" && u.Hostname() != "" && u.User == nil && u.RawQuery == "" && u.Fragment == "" && u.Path == ""
}
