package ocispec

import (
	"encoding/json"
	"errors"
	"slices"

	"github.com/hejw/basalt/internal/policy"
	"golang.org/x/sys/unix"
)

type argument struct {
	Index    uint   `json:"index"`
	Value    uint64 `json:"value"`
	ValueTwo uint64 `json:"valueTwo,omitempty"`
	Op       string `json:"op"`
}
type rule struct {
	Names  []string   `json:"names"`
	Action string     `json:"action"`
	Args   []argument `json:"args,omitempty"`
	Errno  *uint      `json:"errnoRet,omitempty"`
}
type profile struct {
	DefaultAction string   `json:"defaultAction"`
	DefaultErrno  *uint    `json:"defaultErrnoRet,omitempty"`
	Architectures []string `json:"architectures,omitempty"`
	Flags         []string `json:"flags,omitempty"`
	Syscalls      []rule   `json:"syscalls"`
	Listener      string   `json:"listenerPath,omitempty"`
}

func denied(action string) bool {
	return slices.Contains([]string{"SCMP_ACT_ERRNO", "SCMP_ACT_KILL", "SCMP_ACT_KILL_THREAD", "SCMP_ACT_KILL_PROCESS", "SCMP_ACT_TRAP"}, action)
}

// Keep stricter caller restrictions, and intersect each allowed syscall with
// the existing workload allowlist. Native ABI filtering is performed by runc.
func confinedProfile(raw json.RawMessage) (profile, error) {
	var p profile
	normal := policy.SyscallNames()
	flags := uint64(unix.CLONE_NEWUSER | unix.CLONE_NEWPID | unix.CLONE_NEWNS | unix.CLONE_NEWNET | unix.CLONE_NEWUTS | unix.CLONE_NEWIPC | unix.CLONE_NEWCGROUP)
	limited := map[string][][]argument{"clone": {{{Index: 0, Value: flags, Op: "SCMP_CMP_MASKED_EQ"}}}}
	for _, name := range []string{"socket", "socketpair"} {
		for _, family := range []uint64{unix.AF_INET, unix.AF_INET6, unix.AF_UNIX} {
			limited[name] = append(limited[name], []argument{{Index: 0, Value: family, Op: "SCMP_CMP_EQ"}})
		}
	}
	if len(raw) == 0 || string(raw) == "null" {
		p.DefaultAction = "SCMP_ACT_ERRNO"
		p.Syscalls = []rule{{Names: normal, Action: "SCMP_ACT_ALLOW"}}
		for _, name := range []string{"clone", "socket", "socketpair"} {
			for _, args := range limited[name] {
				p.Syscalls = append(p.Syscalls, rule{Names: []string{name}, Action: "SCMP_ACT_ALLOW", Args: args})
			}
		}
		enosys := uint(unix.ENOSYS)
		p.Syscalls = append(p.Syscalls, rule{Names: []string{"clone3"}, Action: "SCMP_ACT_ERRNO", Errno: &enosys})
		return p, nil
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return p, err
	}
	if !denied(p.DefaultAction) || p.Listener != "" {
		return p, errors.New("OCI profile must default to deny and cannot delegate decisions")
	}
	// The native ABI is the only ABI covered by the workload's syscall allowlist.
	p.Architectures = nil
	var out []rule
	for _, r := range p.Syscalls {
		if denied(r.Action) {
			out = append(out, r)
			continue
		}
		if r.Action != "SCMP_ACT_ALLOW" {
			return p, errors.New("unsupported OCI seccomp action")
		}
		allowed := []string{}
		for _, name := range r.Names {
			if slices.Contains(normal, name) {
				allowed = append(allowed, name)
				continue
			}
			for _, args := range limited[name] {
				combined := r
				combined.Names = []string{name}
				combined.Args = slices.Clone(r.Args)
				// libseccomp cannot combine two predicates on the same argument. Retain
				// an existing exact predicate only when it meets our native restriction.
				for _, a := range r.Args {
					if a.Index != 0 {
						continue
					}
					if a.Op != "SCMP_CMP_EQ" && a != args[0] {
						return p, errors.New("unsupported overlapping OCI seccomp argument")
					}
					match := a == args[0] || a.Op == "SCMP_CMP_EQ" && (args[0].Op == "SCMP_CMP_EQ" && a.Value == args[0].Value || args[0].Op == "SCMP_CMP_MASKED_EQ" && a.Value&args[0].Value == args[0].ValueTwo)
					if match {
						out = append(out, combined)
					}
					goto next
				}
				combined.Args = append(combined.Args, args...)
				out = append(out, combined)
			next:
			}
		}
		if len(allowed) > 0 {
			r.Names = allowed
			out = append(out, r)
		}
	}
	hasClone3Deny := false
	for _, r := range out {
		if denied(r.Action) && slices.Contains(r.Names, "clone3") {
			hasClone3Deny = true
			break
		}
	}
	if !hasClone3Deny {
		enosys := uint(unix.ENOSYS)
		out = append(out, rule{Names: []string{"clone3"}, Action: "SCMP_ACT_ERRNO", Errno: &enosys})
	}
	p.Syscalls = out
	return p, nil
}
