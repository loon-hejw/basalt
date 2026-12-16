package cluster

import "github.com/hejw/basalt/internal/policy"

func (s *server) admitPolicy(spec *Spec, p Principal) error {
	effective, err := policy.Restrict(spec.Policy, s.cfg.PolicyCeiling)
	if err != nil {
		return err
	}
	spec.Policy = effective
	// normalize derives hard quotas from explicit requests and policy ceilings.
	// Legacy stage disk budgets also apply to workers without filesystem quotas.
	return spec.normalize(p)
}
