package cgroups

import "testing"

func TestParseMemory(t *testing.T) {
	for _, c := range []struct {
		in   string
		want int64
	}{
		{"1024", 1024}, {"1k", 1024}, {"1K", 1024},
		{"256m", 256 << 20}, {"256M", 256 << 20},
		{"2g", 2 << 30}, {"2G", 2 << 30},
	} {
		if got, err := parseMemory(c.in); err != nil || got != c.want {
			t.Errorf("parseMemory(%q) = %d (%v), want %d", c.in, got, err, c.want)
		}
	}
	for _, in := range []string{"", "abc", "12x", "m"} {
		if _, err := parseMemory(in); err == nil {
			t.Errorf("parseMemory(%q) expected error", in)
		}
	}
}

func TestParseCPU(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"0.5", "50000 100000"}, {"1", "100000 100000"}, {"2", "200000 100000"},
		{"50%", "50000 100000"}, {"100%", "100000 100000"},
	} {
		if got, err := parseCPU(c.in); err != nil || got != c.want {
			t.Errorf("parseCPU(%q) = %q (%v), want %q", c.in, got, err, c.want)
		}
	}
	for _, in := range []string{"", "abc", "%", "-1", "NaN", "Inf", "-Inf", "1e308", "0.00000001"} {
		if _, err := parseCPU(in); err == nil {
			t.Errorf("parseCPU(%q) expected error", in)
		}
	}
}
