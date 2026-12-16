//go:build darwin || linux

package session

import (
	"context"
	"net"
	"net/url"

	"github.com/hejw/basalt/internal/egress"
	"github.com/hejw/basalt/internal/policy"
)

func (t Task) SecurityPolicy() *policy.Policy {
	if t.Workload == nil {
		return nil
	}
	return t.Workload.Spec.Policy
}

func (m *Manager) serveProxy(ctx context.Context, l net.Listener, t Task) (*egress.Server, []byte, error) {
	var protected []string
	for _, p := range m.profiles {
		if p.Endpoint != "" {
			u, _ := url.Parse(p.Endpoint) // Open validated every profile.
			protected = append(protected, u.Hostname())
		}
	}
	p := &egress.Policy{Protected: protected}
	var tenant, owner string
	if t.Workload != nil {
		tenant = t.Workload.Spec.Tenant
		owner = t.Workload.Spec.Owner
	}
	ca, err := p.Configure(t.SecurityPolicy(), tenant, owner)
	if err != nil {
		l.Close()
		return nil, nil, err
	}
	server := egress.NewServer(ctx, p)
	go server.Serve(l)
	return server, ca, nil
}
