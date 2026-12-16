package cluster

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/hejw/basalt/internal/driver"
)

func TestForkReservesAnIdempotentBatchOnItsParentsNode(t *testing.T) {
	st := testStore(t)
	ctx := t.Context()
	p := Principal{Tenant: "fork", Owner: "alice"}
	r := vmReport()
	r.CPUs, r.Memory = 8, 4096
	offer := r.Backends[driver.MicroVM]
	offer.Fork = true
	r.Backends[driver.MicroVM] = offer
	if err := st.heartbeat(ctx, "a", r); err != nil {
		t.Fatal(err)
	}
	spec := Spec{Storage: "nfs", CPUs: 1, Memory: 256}
	if err := spec.normalize(p); err != nil {
		t.Fatal(err)
	}
	parent, err := st.submit(ctx, p, "parent", spec)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := st.place(ctx); !ok || err != nil {
		t.Fatal(ok, err)
	}
	parent, err = st.task(ctx, parent.ID)
	if err != nil {
		t.Fatal(err)
	}
	parent.Provisioned = true
	if err = st.transition(ctx, parent, "running", ""); err != nil {
		t.Fatal(err)
	}
	if _, err = st.db.Exec("UPDATE lksb_tasks SET expires_at=now()+interval '2 hours' WHERE id=$1", parent.ID); err != nil {
		t.Fatal(err)
	}
	_, err = st.reserveFork(ctx, p, parent.ID, "too-many", 3)
	requireCode(t, err, 429)
	children, err := st.reserveFork(ctx, p, parent.ID, "fork-two", 2)
	if err != nil || len(children) != 2 {
		t.Fatal(children, err)
	}
	repeated, err := st.reserveFork(ctx, p, parent.ID, "fork-two", 2)
	if err != nil || !slices.Equal(repeated, children) {
		t.Fatal(repeated, err)
	}
	for _, id := range children {
		child, err := st.owned(ctx, p, id)
		if err != nil || child.State != forkState || child.Node != parent.Node || child.ForkParent != parent.ID {
			t.Fatal(child, err)
		}
		var same bool
		if err = st.db.QueryRow("SELECT c.expires_at=p.expires_at FROM lksb_tasks c JOIN lksb_tasks p ON p.id=c.fork_parent WHERE c.id=$1", id).Scan(&same); err != nil || !same {
			t.Fatal("fork lost deadline", err)
		}
		group, err := st.forkChildren(ctx, id)
		if err != nil || !slices.Equal(group, children) {
			t.Fatal(group, err)
		}
	}
	_, err = st.reserveFork(ctx, Principal{Tenant: "fork", Owner: "eve"}, parent.ID, "fork-two", 2)
	requireCode(t, err, 404)

	var requests atomic.Int32
	var partial atomic.Bool
	worker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var c command
		if err := json.NewDecoder(r.Body).Decode(&c); err != nil {
			t.Error(err)
			return
		}
		if partial.Load() {
			switch {
			case c.Op == "fork":
				jsonReply(w, 200, observation{Error: "batch interrupted"})
			case c.Op == opStatus && c.Task.ID == children[0]:
				// DELETE arrives after this sibling was read, before its status reply.
				if err := st.action(ctx, p, c.Task.ID, "delete"); err != nil {
					t.Error(err)
				}
				jsonReply(w, 200, observation{State: "absent"})
			case c.Op == opRemove && c.Task.ID == children[0]:
				jsonReply(w, 200, observation{State: "absent"})
			default:
				jsonReply(w, 200, observation{State: "running"})
			}
			return
		}
		if c.Op != "fork" || c.Task.ID != parent.ID || !slices.Equal(c.Children, children) {
			t.Errorf("unexpected provision request %v", c)
		}
		requests.Add(1)
		jsonReply(w, 200, observation{State: "running"})
	}))
	defer worker.Close()
	control := server{store: st, cfg: ServerConfig{Workers: map[string]string{"a": worker.URL}}, clients: map[string]*http.Client{"a": worker.Client()}}
	first, err := st.task(ctx, children[0])
	if err != nil {
		t.Fatal(err)
	}
	if err = control.reconcileFork(ctx, first); err != nil {
		t.Fatal(err)
	}
	if err = control.reconcileFork(ctx, first); err != nil || requests.Load() != 1 {
		t.Fatal("replayed completed fork", requests.Load(), err)
	}
	for _, id := range children {
		state, err := st.task(ctx, id)
		if err != nil || state.State != "running" || !state.Provisioned {
			t.Fatal(state, err)
		}
	}
	partial.Store(true)
	if _, err := st.db.Exec("UPDATE lksb_tasks SET state='forking',deleting=false WHERE id=$1 OR id=$2", children[0], children[1]); err != nil {
		t.Fatal(err)
	}
	if err = control.reconcileFork(ctx, Task{ID: children[1], ForkParent: parent.ID}); err != nil {
		t.Fatal(err)
	}
	for i, want := range []string{"deleted", "running"} {
		got, err := st.task(ctx, children[i])
		if err != nil || got.State != want || got.Failure != "" {
			t.Fatalf("child %d: %s %s %v", i, got.State, got.Failure, err)
		}
	}

	// Upgrade an unprovisioned sibling left behind by an older controller.
	if _, err = st.db.Exec("UPDATE lksb_tasks SET state='failed',deleting=true,provisioned=false WHERE id=$1", children[0]); err != nil {
		t.Fatal(err)
	}
	due, err := st.due(ctx)
	if err != nil || !slices.ContainsFunc(due, func(t dueTask) bool { return t.id == children[0] }) {
		t.Fatalf("historical deletion not due: %+v, %v", due, err)
	}
	for _, want := range []string{"removing", "deleted"} {
		if err = control.reconcile(ctx, children[0]); err != nil {
			t.Fatal(err)
		}
		child, err := st.task(ctx, children[0])
		if err != nil || child.State != want {
			t.Fatalf("historical deletion: %s, %v", child.State, err)
		}
	}
}
