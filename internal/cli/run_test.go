package cli

import (
	"runtime"
	"strings"
	"testing"
)

func TestValidateRunArgs(t *testing.T) {
	// no command and no image -> error
	if err := validateRunArgs(nil, ""); err == nil {
		t.Error("expected error for no command and no image")
	}
	// no command but image present -> ok (entrypoint will be used)
	if err := validateRunArgs(nil, "nginx:latest"); err != nil {
		t.Errorf("no-command+image should be ok, got %v", err)
	}
	// command present, no image -> ok (host rootfs)
	if err := validateRunArgs([]string{"echo", "hi"}, ""); err != nil {
		t.Errorf("command+no-image should be ok, got %v", err)
	}
}

func TestRunFlagsHostNetworkAndCapAdd(t *testing.T) {
	cmd := NewRootCommand(t.TempDir())
	runCmd, _, err := cmd.Find([]string{"run"})
	if err != nil {
		t.Fatal(err)
	}
	if runCmd.Flags().Lookup("cap-add") == nil {
		t.Fatal("missing --cap-add flag on run command")
	}
	if netFlag := runCmd.Flags().Lookup("network"); netFlag == nil || !strings.Contains(netFlag.Usage, "host") || !strings.Contains(netFlag.Usage, "macvlan") {
		t.Fatalf("expected --network usage to mention host and macvlan, got %+v", netFlag)
	}
	if runtime.GOOS != "linux" {
		return
	}
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{
			name: "host_net_with_publish",
			args: []string{"run", "--network", "host", "-p", "8080:80", "--image", "alpine:3.20", "--", "/bin/true"},
			want: "port publishing requires bridge networking",
		},
		{
			name: "privileged_with_cap_add",
			args: []string{"run", "--privileged", "--cap-add", "NET_ADMIN", "--", "/bin/true"},
			want: "--cap-add cannot be combined with --privileged",
		},
		{
			name: "unsupported_cap_add",
			args: []string{"run", "--cap-add", "SYS_ADMIN", "--image", "alpine:3.20", "--", "/bin/true"},
			want: "unsupported Linux capability",
		},
		{
			name: "egress_with_cap_add",
			args: []string{"run", "--network", "egress", "--cap-add", "NET_RAW", "--image", "alpine:3.20", "--", "/bin/true"},
			want: "egress runs are foreground sandbox jobs",
		},
		{
			name: "macvlan_with_publish",
			args: []string{"run", "--network", "macvlan:eth0,10.242.0.21/24", "-p", "8080:80", "--image", "alpine:3.20", "--", "/bin/true"},
			want: "port publishing requires bridge networking",
		},
		{
			name: "macvlan_invalid_cidr",
			args: []string{"run", "--network", "macvlan:eth0,not-a-cidr", "--image", "alpine:3.20", "--", "/bin/true"},
			want: "invalid macvlan IPv4 CIDR",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := NewRootCommand(t.TempDir())
			root.PersistentPreRunE = nil
			root.SetArgs(tc.args)
			err := root.Execute()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("args %v: got err=%v, want substring %q", tc.args, err, tc.want)
			}
		})
	}
}
