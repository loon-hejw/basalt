package rpc

import "github.com/hejw/basalt/internal/policy"

const OpPolicy = "configure_policy_v1"

type GuestPolicy struct {
	Policy *policy.Policy `json:"policy"`
	CA     []byte         `json:"ca,omitempty"`
}
