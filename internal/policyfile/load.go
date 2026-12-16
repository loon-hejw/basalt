package policyfile

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/hejw/basalt/internal/policy"
	"gopkg.in/yaml.v3"
)

// Load parses exactly one versioned policy using a strict decoder.
func Load(name string) (*policy.Policy, error) {
	f, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 65537))
	if err != nil {
		return nil, err
	}
	if len(data) > 65536 {
		return nil, errors.New("policy exceeds 64 KiB")
	}
	var dec interface{ Decode(any) error }
	if strings.EqualFold(filepath.Ext(name), ".json") {
		j := json.NewDecoder(bytes.NewReader(data))
		j.DisallowUnknownFields()
		dec = j
	} else {
		y := yaml.NewDecoder(bytes.NewReader(data))
		y.KnownFields(true)
		dec = y
	}
	var p policy.Policy
	if err := dec.Decode(&p); err != nil {
		return nil, err
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return nil, errors.New("expected a single policy document")
	}
	return &p, p.Normalize()
}
