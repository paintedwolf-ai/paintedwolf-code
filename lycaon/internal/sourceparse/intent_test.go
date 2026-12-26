package sourceparse

import (
	"context"
	"io"
	"maps"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell"
	area "github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/testutil"
)

type previewQueue struct {
	source *graph.Source
	intent relation.Intent
	plan   relation.Preview
	count  int
}

func (q *previewQueue) Admit(context.Context, []relation.Intent) error { return nil }

func (q *previewQueue) Enqueue(ctx context.Context, waiting []relation.Intent) map[string]error {
	left := map[string]error{}
	for _, intent := range waiting {
		q.count++
		q.intent = intent
		var err error
		if q.plan, err = q.source.Preview(ctx, intent); err != nil {
			left[intent.PlanID] = err
		}
	}
	return left
}

func (q *previewQueue) Catalog(context.Context, string) (map[string][][]any, error) {
	return map[string][][]any{"edit_plans": nil, "edit_hunks": nil}, nil
}

func selectedPreview(t *testing.T, w workspace, request string) relation.Preview {
	t.Helper()
	original := maps.Clone(w)
	dir := area.NewDirectory(t.TempDir(), nil)
	defer dir.Close()
	reg := inventory{area.Inventory{Scope: area.Scope{Project: "app", Session: "review", Actor: "owner"}, Roots: []area.Root{{ID: "fixture", Label: "sample", Authority: "visible", Visible: true}}}}
	frame, err := dir.Capture(t.Context(), reg, reg.Scope)
	testutil.FailErr(t, "capture roots", err)
	q := &previewQueue{}
	c := &command{p: New()}
	c.cache = graph.NewCacheWithBudget(c)
	defer c.cache.Revoke(frame.Entries()[0].Key)
	broker, err := frame.StoredBroker("/db", true, func(ctx context.Context, key, id string) (relation.Source, io.Closer, error) {
		q.source = graph.NewSourceWithBudget(c.cache, leased{w, key, 1}, c.p, c)
		return q.source, q.source, nil
	})
	testutil.FailErr(t, "bind analysis", err)
	for _, step := range []struct {
		id, sql string
		commits int
	}{{"discard", "BEGIN;" + request + "ROLLBACK;", 0}, {"commit", request, 1}} {
		result, err := shell.Run(t.Context(), shell.Invocation{Broker: broker, Budget: c, Args: []string{"/db/sample.db", step.sql}, OperationID: step.id, Previews: q, AdmitWrite: func(context.Context, shell.Write) error { return nil }})
		testutil.FailErr(t, "run SQL-selected request", err)
		if result.Status != 0 || len(result.Commits) != step.commits || q.count != step.commits || !maps.Equal(w, original) {
			t.Fatalf("unexpected preview publication %+v %+v", result, q)
		}
	}
	if q.intent.PlanID == "" || q.plan.Reason != "" || len(q.plan.Hunks) == 0 {
		t.Fatalf("missing committed SQL preview %+v", q)
	}
	return q.plan
}

func TestSQLSelectsPreviewOnlyAfterCommit(t *testing.T) {
	w := workspace{"lib.py": "def old(): return 1\n", "app.py": "from lib import old as h\ndef run(): return h()\n"}
	const request = "INSERT INTO rename_requests(snapshot_id,definition_id,new_name) SELECT s.snapshot_id,d.id,'fresh' FROM definitions d CROSS JOIN snapshot s WHERE d.qualified_name='lib.old';"
	plan := selectedPreview(t, w, request)
	if len(plan.Hunks) != 2 || plan.Hunks[0].Path != "app.py" || plan.Hunks[1].Path != "lib.py" || plan.Hunks[0].Replacement != "fresh" || plan.Hunks[1].Replacement != "fresh" {
		t.Fatalf("missing selected alias update: %+v", plan)
	}
}

func checkSQLSelection(t *testing.T, w workspace, op string, document bool, want []relation.Hunk) {
	t.Helper()
	const rename = "INSERT INTO rename_requests(snapshot_id,definition_id,new_name) SELECT s.snapshot_id,d.id,'fresh' FROM definitions d CROSS JOIN snapshot s WHERE d.name='old';"
	const retarget = "INSERT INTO retarget_requests(snapshot_id,site_id,expected_callee_id,replacement_id) SELECT s.snapshot_id,c.site_id,c.callee_id,d.id FROM calls c CROSS JOIN snapshot s CROSS JOIN definitions d WHERE d.name='other';"
	switch op {
	case "references":
		status := 3
		if document {
			status = 0
		}
		got := managed(t, w).query(t, "SELECT count(*) FROM refs r JOIN definitions d ON r.target_id=d.id WHERE d.name='old';", status)
		if got != "1\n" {
			t.Fatalf("wrong SQL reference inventory %q", got)
		}
		return
	case "rename", "retarget":
		query := rename
		if op == "retarget" {
			query = retarget
		}
		got := selectedPreview(t, w, query).Hunks
		if len(got) != len(want) {
			t.Fatalf("SQL selected %v, expected %v", got, want)
		}
		for idx, h := range got {
			expected := want[idx]
			if h.Path != expected.Path || h.Start != expected.Start || h.End != expected.End || h.Original != expected.Original || h.Replacement != expected.Replacement || h.Digest != expected.Digest {
				t.Errorf("SQL changed selected range %+v want %+v", h, expected)
			}
		}
	default:
		t.Fatalf("unexercised SQL operation %q", op)
	}
}
