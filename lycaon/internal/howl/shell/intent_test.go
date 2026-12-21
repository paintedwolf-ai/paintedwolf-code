package shell

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/testutil"
)

type queue struct {
	plans      map[string]relation.Intent
	fail       bool
	deliveries int
}

func (q *queue) Enqueue(ctx context.Context, intent relation.Intent) error {
	q.plans[intent.PlanID] = intent
	q.deliveries++
	if q.fail {
		return errors.New("interrupted acknowledgement")
	}
	return nil
}
func (q *queue) Catalog(ctx context.Context, rootID string) (map[string][][]any, error) {
	catalog := map[string][][]any{"edit_plans": nil, "edit_hunks": nil}
	for id, p := range q.plans {
		if p.RootID != rootID {
			continue
		}
		op := "retarget"
		if p.Rename != nil {
			op = "rename"
		}
		catalog["edit_plans"] = append(catalog["edit_plans"], []any{id, p.SnapshotID, op, "pending", int64(0), nil, nil})
	}
	return catalog, nil
}

func TestIntentPublication(t *testing.T) {
	h := graphHost(t)
	h.facts["files"] = [][]any{{"a.py", "python", "digest-a"}}
	h.facts["definitions"] = [][]any{{"x", "x", "x", "function", "a.py", int64(1), int64(1), "python"}}
	h.facts["calls"] = append(h.facts["calls"],
		[]any{"x", "b", "a.py", int64(3), int64(0), "a", "x", "b", int64(1), "discarded", "python"},
		[]any{"x", "e", "a.py", int64(4), int64(0), "d", "x", "e", int64(1), "discarded", "python"},
	)
	q := &queue{plans: map[string]relation.Intent{}}
	original := relation.Origin{SessionID: "session", Agent: "worker", Turn: 2, MessageID: "message", ToolCallID: "call"}
	origin := original
	run := func(id, text string, status int, want string) Result {
		t.Helper()
		var out bytes.Buffer
		r, err := Run(t.Context(), Invocation{Args: []string{mainPath, text}, Broker: h, Budget: h, OperationID: id, Origin: origin, Previews: q, AdmitWrite: func(context.Context, Write) error { return nil }, Stdout: &out})
		if r.Status != status || out.String() != want || (err != nil) != (status == 1) {
			t.Fatalf("%q got %+v %v %q", text, r, err, out.String())
		}
		return r
	}
	const rename = "INSERT INTO rename_requests(snapshot_id,definition_id,new_name) VALUES('pinned','x','better');"
	const retarget = "INSERT INTO retarget_requests(snapshot_id,site_id,expected_callee_id,replacement_id) VALUES('pinned','a','b','c'),('pinned','d','e','f');"
	for i, text := range []string{
		"INSERT INTO rename_requests(snapshot_id,definition_id,new_name) VALUES('old','x','z')",
		"INSERT INTO rename_requests(snapshot_id,definition_id,new_name) VALUES('pinned','x','z'),('pinned','x','w')",
		"INSERT INTO retarget_requests(snapshot_id,site_id,expected_callee_id,replacement_id) VALUES('pinned','a','b','c'),('pinned','a','b','f')",
		"BEGIN;" + rename + "SELECT * FROM missing;",
		"INSERT INTO rename_requests(snapshot_id,definition_id,new_name) VALUES('pinned','x',x'6162')",
		"SELECT * FROM rename_requests",
	} {
		run(fmt.Sprint(i), text, 1, "")
	}
	run("discard", "BEGIN;"+rename+"ROLLBACK;", 0, "")
	if empty := run("empty", "INSERT INTO rename_requests(snapshot_id,definition_id,new_name) SELECT 'pinned','x','z' WHERE 0", 1, ""); len(empty.Commits) != 0 {
		t.Fatalf("empty committed %+v", empty)
	}
	if empty := run("empty tx", "BEGIN; INSERT INTO rename_requests(snapshot_id,definition_id,new_name) SELECT 'pinned','x','z' WHERE 0; COMMIT;", 1, ""); len(empty.Commits) != 0 {
		t.Fatalf("empty transaction committed %+v", empty)
	}
	if q.deliveries != 0 {
		t.Fatal("uncommitted preview")
	}
	q.fail = true
	r := run("pending", "BEGIN; SAVEPOINT s;"+retarget+"ROLLBACK TO s;"+rename+"COMMIT;", 1, "")
	if len(r.Commits) != 1 || r.Commits[0].Generation != 1 || len(q.plans) != 1 || q.deliveries != 1 {
		t.Fatalf("missing receipt %+v %+v", r, q)
	}
	origin = relation.Origin{SessionID: "session", Agent: "parent", Turn: 5, MessageID: "later", ToolCallID: "retry"}
	q.fail = false
	invoke(t, h, "read", 0, "1\n", "-readonly", mainPath, "SELECT 1")
	if q.deliveries != 1 {
		t.Fatal("unexpected retry")
	}
	retry := run("pending", rename, 1, "")
	if len(retry.Commits) != 1 || retry.Commits[0] != r.Commits[0] {
		t.Fatalf("receipt changed after recovery %+v => %+v", r.Commits, retry.Commits)
	}
	if len(q.plans) != 1 || q.deliveries != 2 {
		t.Fatalf("non-idempotent handoff %+v", q)
	}
	for _, plan := range q.plans {
		if plan.Origin != original || !plan.ValidID() || plan.Rename == nil || plan.Rename.NewName != "better" || len(plan.Retarget) != 0 {
			t.Fatal("lost intent")
		}
	}
	run("targets", retarget, 0, "")
	run("catalog", "SELECT operation,state FROM howl.edit_plans ORDER BY operation;", 0, "rename|pending\nretarget|pending\n")
	if len(q.plans) != 2 || q.deliveries != 3 {
		t.Fatalf("unexpected replay %+v", q)
	}
}

func TestHistoricalRequestSelection(t *testing.T) {
	h := graphHost(t)
	invoke(t, h, "seed", 0, "", mainPath, "CREATE TABLE q AS SELECT snapshot_id FROM snapshot")
	s, err := openWorkspace(t.Context(), Invocation{Broker: h, Budget: h}, mainPath, false)
	testutil.FailErr(t, "open workspace", err)
	if _, err := s.store.c.ExecContext(t.Context(), "UPDATE main.howl_objects SET evidence=replace(evidence,'pinned','prior') WHERE name='q'"); err != nil {
		testutil.FailErr(t, "exec context", err)
	}
	if err := s.close(t.Context()); err != nil {
		testutil.FailErr(t, "close", err)
	}
	q := &queue{plans: map[string]relation.Intent{}}
	r, err := Run(t.Context(), Invocation{Args: []string{mainPath, "INSERT INTO rename_requests(snapshot_id,definition_id,new_name) SELECT snapshot_id,'x','y' FROM q"}, Broker: h, Budget: h, OperationID: "stale", Previews: q, AdmitWrite: func(context.Context, Write) error { return nil }})
	if err == nil || len(r.Commits) != 0 || q.deliveries != 0 {
		t.Fatalf("mixed generations permitted %+v %v", r, err)
	}
}
