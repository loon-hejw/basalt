package runtime

import (
	"bytes"
	"reflect"
	"testing"
)

func TestParseInitArgs(t *testing.T) {
	// Simulated argv inside the re-exec'd process:
	// os.Args = ["/proc/self/exe", "__init", "/bin/echo", "hello"]
	argv := []string{"/proc/self/exe", "__init", "/bin/echo", "hello"}

	userArgs, err := parseInitArgs(argv)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	want := []string{"/bin/echo", "hello"}
	if !reflect.DeepEqual(userArgs, want) {
		t.Errorf("got %v, want %v", userArgs, want)
	}
}

func TestParseInitArgsMissingCommand(t *testing.T) {
	// No user command after the sentinel.
	argv := []string{"/proc/self/exe", "__init"}

	_, err := parseInitArgs(argv)
	if err == nil {
		t.Error("expected error when no command is given, got nil")
	}
}

func TestIsInitProcess(t *testing.T) {
	if !IsInitProcess([]string{"/proc/self/exe", "__init", "/bin/sh"}) {
		t.Error("expected IsInitProcess=true when argv[1] is __init")
	}
	if IsInitProcess([]string{"basalt", "run", "alpine"}) {
		t.Error("expected IsInitProcess=false for normal CLI invocation")
	}
	if IsInitProcess([]string{"basalt"}) {
		t.Error("expected IsInitProcess=false when only one arg")
	}
}

func TestWaitForParentRequiresReadinessByte(t *testing.T) {
	for _, input := range [][]byte{nil, {0}, {syncReady}} {
		err := waitForParent(bytes.NewReader(input))
		wantOK := len(input) == 1 && input[0] == syncReady
		if (err == nil) != wantOK {
			t.Errorf("waitForParent(%v) = %v", input, err)
		}
	}
}
