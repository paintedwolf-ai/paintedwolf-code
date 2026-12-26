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
	err        error
	full       error
	deliveries int
}

func (q *queue) Admit(context.Context, []relation.Intent) error { return q.full }

func (q *queue) Enqueue(ctx context.Context, waiting []relation.Intent) map[string]error {
	left := map[string]error{}
	for _, intent := range waiting {
		q.plans[intent.PlanID] = intent
		q.deliveries++
		if q.err != nil {
			left[intent.PlanID] = q.err
			continue
		}
		if q.fail {
			left[intent.PlanID] = errors.New("interrupted acknowledgement")
		}
	}
	return left
}
func (q *queue) Catalog(ctx context.Context, rootID string) (map[string][][]any, error) {
	catalog := map[string][][]any{"edit_plans": nil, "edit_hunks": nil}
	for id, p := range q.plans {
		if p.RootID != rootID {
			continue
		}
		op := "retarget"
		if len(p.Rename) > 0 {
			op = "rename"
		}
		for _, target := range p.Targets() {
			catalog["edit_plans"] = append(catalog["edit_plans"], []any{id, p.OperationID, target, p.SnapshotID, op, "pending", int64(0), nil, nil})
		}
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
		if plan.Origin != original || !plan.ValidID() || len(plan.Rename) != 1 || plan.Rename[0].NewName != "better" || len(plan.Retarget) != 0 {
			t.Fatal("lost intent")
		}
	}
	run("targets", retarget, 0, "")
	run("catalog", "SELECT operation,state FROM catalog.edit_plans ORDER BY operation;", 0, "rename|pending\nretarget|pending\nretarget|pending\n")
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

func TestIsDurableOutcomeAndOutboxBoundary(t *testing.T) {
	storageErr := errors.New("storage write failed")
	durableA := &IntentOutcomeError{PlanID: "p1", State: "refused", Reason: "source_changed", Durable: true, Err: storageErr}
	durableB := &IntentOutcomeError{PlanID: "p2", State: "failed", Reason: "no_publication", Durable: true}
	nonDurable := &IntentOutcomeError{PlanID: "p3", State: "failed", Reason: "apply_busy", Durable: false}

	cases := []struct {
		name string
		err  error
		want bool
	}{
		{name: "nil", err: nil, want: false},
		{name: "storage", err: storageErr, want: false},
		{name: "non_durable", err: nonDurable, want: false},
		{name: "durable_direct", err: durableA, want: true},
		{name: "durable_wrapped", err: fmt.Errorf("delivery: %w", durableA), want: true},
		{name: "all_durable_wrapped_join", err: fmt.Errorf("delivery: %w", errors.Join(durableA, durableB)), want: true},
		{name: "mixed_wrapped_join_durable_first", err: fmt.Errorf("delivery: %w", errors.Join(durableA, storageErr)), want: false},
		{name: "mixed_wrapped_join_storage_first", err: fmt.Errorf("delivery: %w", errors.Join(storageErr, durableA)), want: false},
		{name: "nested_mixed_wrapped_join", err: fmt.Errorf("outer: %w", errors.Join(durableA, fmt.Errorf("inner: %w", errors.Join(durableB, storageErr)))), want: false},
		{name: "empty_join", err: errors.Join(nil, nil), want: false},
	}
	for _, tc := range cases {
		if got := IsDurableOutcome(tc.err); got != tc.want {
			t.Errorf("IsDurableOutcome(%s) = %t, want %t (err=%v)", tc.name, got, tc.want, tc.err)
		}
	}

	// Outbox boundary: wrapped mixed joins in either order must preserve howl_outbox,
	// whereas an all-durable wrapped join drains it.
	h := graphHost(t)
	h.facts["files"] = [][]any{{"a.py", "python", "digest-a"}}
	h.facts["definitions"] = [][]any{{"x", "x", "x", "function", "a.py", int64(1), int64(1), "python"}}
	q := &queue{
		plans: map[string]relation.Intent{},
		err:   fmt.Errorf("delivery: %w", errors.Join(durableA, storageErr)),
	}
	countOutbox := func() int {
		t.Helper()
		s, err := openWorkspace(t.Context(), Invocation{Broker: h, Budget: h}, mainPath, true)
		testutil.FailErr(t, "open ro workspace", err)
		defer func() { _ = s.close(t.Context()) }()
		var n int
		testutil.FailErr(t, "count outbox", s.store.c.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM main.howl_outbox").Scan(&n))
		return n
	}
	admit := func(context.Context, Write) error { return nil }
	_, err := Run(t.Context(), Invocation{
		Args:   []string{mainPath, "INSERT INTO rename_requests(snapshot_id,definition_id,new_name) SELECT snapshot_id,'x','better' FROM snapshot;"},
		Broker: h, Budget: h, OperationID: "mixed-durable-first", Previews: q, AdmitWrite: admit,
	})
	if err == nil || IsDurableOutcome(err) {
		t.Fatalf("mixed wrapped join (durable first) = %v, want non-durable error", err)
	}
	if n := countOutbox(); n != 1 {
		t.Fatalf("howl_outbox deleted on mixed wrapped join (durable first): count=%d", n)
	}

	// Retry on reopen with reversed mixed wrapped join (storage first): outbox must still remain.
	q.err = fmt.Errorf("delivery: %w", errors.Join(storageErr, durableA))
	_, err = Run(t.Context(), Invocation{
		Args: []string{mainPath, "SELECT 1;"}, Broker: h, Budget: h, OperationID: "mixed-durable-first", Previews: q, AdmitWrite: admit,
	})
	if err == nil || IsDurableOutcome(err) {
		t.Fatalf("mixed wrapped join (storage first) = %v, want non-durable error", err)
	}
	if n := countOutbox(); n != 1 {
		t.Fatalf("howl_outbox deleted on mixed wrapped join (storage first): count=%d", n)
	}

	// Retry on reopen with all-durable wrapped join: outbox drains cleanly
	// without leaking the earlier operation's durable refusal into an
	// unrelated subsequent write.
	q.err = fmt.Errorf("delivery: %w", errors.Join(durableA, durableB))
	r, err := Run(t.Context(), Invocation{
		Args: []string{mainPath, "CREATE TABLE later_write(n);"}, Broker: h, Budget: h, OperationID: "all-durable", Previews: q, AdmitWrite: admit,
	})
	if err != nil || len(r.Commits) != 1 {
		t.Fatalf("unrelated write while draining all-durable outbox = %+v %v, want 1 commit and nil error", r, err)
	}
	if n := countOutbox(); n != 0 {
		t.Fatalf("howl_outbox not drained on all-durable wrapped join: count=%d", n)
	}
}
