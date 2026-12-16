package network

import (
	"reflect"
	"testing"
)

func TestParsePortMapping(t *testing.T) {
	cases := []struct {
		in        string
		host, ctr int
		wantErr   bool
	}{
		{"8080:80", 8080, 80, false},
		{"80:80", 80, 80, false},
		{"8080", 0, 0, true},
		{"a:80", 0, 0, true},
		{"8080:b", 0, 0, true},
		{"", 0, 0, true},
	}
	for _, c := range cases {
		host, ctr, err := ParsePortMapping(c.in)
		if c.wantErr {
			if err == nil {
				t.Errorf("ParsePortMapping(%q) expected error", c.in)
			}
			continue
		}
		if err != nil {
			t.Errorf("ParsePortMapping(%q) error: %v", c.in, err)
			continue
		}
		if host != c.host || ctr != c.ctr {
			t.Errorf("ParsePortMapping(%q) = (%d,%d), want (%d,%d)", c.in, host, ctr, c.host, c.ctr)
		}
	}
}

func TestMasqueradeRuleArgs(t *testing.T) {
	got := masqueradeRuleArgs()
	want := []string{
		"-t", "nat", "POSTROUTING",
		"-s", "172.18.0.0/16", "!", "-o", "basalt0",
		"-j", "MASQUERADE",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("masqueradeRuleArgs = %v, want %v", got, want)
	}
}

func TestDNATRuleArgs(t *testing.T) {
	got := dnatRuleArgs(8080, "172.18.0.2", 80)
	want := []string{
		"-t", "nat", "PREROUTING",
		"-p", "tcp", "--dport", "8080",
		"-j", "DNAT", "--to-destination", "172.18.0.2:80",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("dnatRuleArgs = %v, want %v", got, want)
	}
}

func TestWithVerb(t *testing.T) {
	cases := []struct {
		name string
		verb string
		args []string
		want []string
	}{
		{
			// nf_tables requires "-t <table>" before the verb, so the verb
			// must be spliced in after the table specifier.
			name: "table specifier splices verb after it",
			verb: "-A",
			args: []string{"-t", "nat", "POSTROUTING", "-j", "MASQUERADE"},
			want: []string{"-w", "5", "-t", "nat", "-A", "POSTROUTING", "-j", "MASQUERADE"},
		},
		{
			name: "check verb spliced after table",
			verb: "-C",
			args: []string{"-t", "nat", "PREROUTING", "--dport", "8080"},
			want: []string{"-w", "5", "-t", "nat", "-C", "PREROUTING", "--dport", "8080"},
		},
		{
			name: "delete port mapping",
			verb: "-D",
			args: []string{"-t", "nat", "PREROUTING", "--dport", "8080"},
			want: []string{"-w", "5", "-t", "nat", "-D", "PREROUTING", "--dport", "8080"},
		},
		{
			name: "no table specifier prepends verb",
			verb: "-A",
			args: []string{"FORWARD", "-j", "ACCEPT"},
			want: []string{"-w", "5", "-A", "FORWARD", "-j", "ACCEPT"},
		},
		{
			name: "empty args prepends verb",
			verb: "-D",
			args: []string{},
			want: []string{"-w", "5", "-D"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := withVerb(c.verb, c.args)
			if !reflect.DeepEqual(got, c.want) {
				t.Errorf("withVerb(%q, %v) = %v, want %v", c.verb, c.args, got, c.want)
			}
		})
	}
}
