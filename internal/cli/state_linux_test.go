package cli

import (
	"bytes"
	"strings"
	"testing"

	"github.com/hejw/basalt/internal/state"
)

func TestInspectAndPsRefreshWithoutWriting(t *testing.T) {
	st := state.NewStore(t.TempDir())
	c := &state.Container{ID: "example", Status: state.StatusRunning, PID: 0}
	if err := st.Save(c); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"ps", "-a"}, {"inspect", c.ID}} {
		root := NewRootCommand(st.Root)
		var buf bytes.Buffer
		root.SetArgs(args)
		root.SetOut(&buf)
		if err := root.Execute(); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(buf.String(), state.StatusExited) {
			t.Fatalf("incorrect output: %s", buf.String())
		}
		after, err := st.Load(c.ID)
		if err != nil || after.Status != state.StatusRunning {
			t.Fatalf("read-only command changed state: %+v %v", after, err)
		}
	}
}
