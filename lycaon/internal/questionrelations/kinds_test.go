package questionrelations_test

import (
	"database/sql"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/questionledgers"
	"github.com/lycaon/lycaon/internal/questionrelations"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Every row belongs to one record kind. A session that may read only that kind
// sees it, and one that may read only the other is told that it is withheld.
func TestEachRowIsShownForItsOwnKindOnly(t *testing.T) {
	ctx, store := t.Context(), openTestDB(t)
	now := time.Now().UTC().Format(time.RFC3339Nano)
	seedSession(t, store, "coord-1", "")
	seedSession(t, store, "worker-1", "coord-1")
	bindDoneScan(t, store, "scan-1", "coord-1")
	for _, seed := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, prompt, brief, status, created_at)
			VALUES ('job-1', ?, 'coord-1', 'worker-1', 'implementer', '', '', 'complete', ?)`, []any{testdbseed.DefaultProjectID, now}},
		{`INSERT INTO worker_results (id, worker_job_id, status, result_json, created_at) VALUES ('res-1', 'job-1', 'complete', '{}', ?)`, []any{now}},
		{`INSERT INTO worker_baselines (id, job_id, created_at) VALUES ('00000000-0000-4000-8000-000000000001', 'job-1', ?)`, []any{now}},
		{`UPDATE worker_jobs SET workspace_overlay_id = '00000000-0000-4000-8000-000000000001', merge_status = 'pending' WHERE id = 'job-1'`, nil},
	} {
		_, err := store.ExecContext(ctx, seed.sql, seed.args...)
		testutil.FailErr(t, seed.sql, err)
	}
	wtx, err := store.BeginTx(ctx, nil)
	testutil.FailErr(t, "begin write", err)
	_, err = questionledgers.RecordDecisionOpenedTx(ctx, wtx, questionledgers.DecisionOpenInput{
		ParentSessionID: "coord-1", ChildSessionID: "worker-1", JobID: "job-1", Question: "Which?", Options: []string{"A", "B"}, BlockerClass: "decision",
	})
	testutil.FailErr(t, "open decision", err)
	testutil.FailErr(t, "commit", wtx.Commit())

	tx, err := store.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	testutil.FailErr(t, "begin read", err)
	defer func() { _ = tx.Rollback() }()
	guards := idleGuards(true, false)
	guards.ResultCarriesOn = settledGuards().ResultCarriesOn
	withheld := func(name recordrelations.Name, readable map[recordrelations.Kind]bool, gaps []recordrelations.Incomplete) {
		t.Helper()
		rel, _ := recordrelations.Lookup(string(name))
		var want []recordrelations.Incomplete
		for _, kind := range rel.Kinds() {
			if !readable[kind] {
				want = append(want, recordrelations.Incomplete{Reason: recordrelations.ReasonWithheldKind, Subject: string(kind), Count: 1})
			}
		}
		if !slices.Equal(gaps, want) {
			t.Errorf("%s with %v readable reports gaps %+v, want %+v", name, readable, gaps, want)
		}
	}
	shown := func(kinds ...recordrelations.Kind) map[string]bool {
		t.Helper()
		rc := questionrelations.ReaderContext{Tx: tx, Guards: guards, Reach: recordrelations.Reach{
			Topology: recordrelations.Topology{SessionID: "coord-1"}, Kinds: map[recordrelations.Kind]bool{},
		}}
		for _, kind := range kinds {
			rc.Reach.Kinds[kind] = true
		}
		out, all := map[string]bool{}, recordrelations.Request{}
		tasks, gaps, err := questionrelations.ReadTasks(ctx, rc, all)
		testutil.FailErr(t, "read tasks", err)
		withheld(recordrelations.Tasks, rc.Reach.Kinds, gaps)
		for _, row := range tasks {
			out["task "+row.Kind] = true
		}
		requirements, gaps, err := questionrelations.ReadRequirements(ctx, rc, all)
		testutil.FailErr(t, "read requirements", err)
		withheld(recordrelations.Requirements, rc.Reach.Kinds, gaps)
		for _, row := range requirements {
			out["requirement "+row.Kind] = true
		}
		events, gaps, err := questionrelations.ReadEvents(ctx, rc, all)
		testutil.FailErr(t, "read events", err)
		withheld(recordrelations.Events, rc.Reach.Kinds, gaps)
		for _, row := range events {
			out["event "+row.Kind] = true
		}
		workers, err := questionrelations.ReadWorkerDetails(ctx, rc, all)
		testutil.FailErr(t, "read worker details", err)
		if len(workers) > 0 {
			out["worker details"] = true
		}
		scans, err := questionrelations.ReadScanDetails(ctx, rc, all)
		testutil.FailErr(t, "read scan details", err)
		if len(scans) > 0 {
			out["scan details"] = true
		}
		decisions, err := questionrelations.ReadDecisionDetails(ctx, rc, all)
		testutil.FailErr(t, "read decision details", err)
		if len(decisions) > 0 {
			out["decision details"] = true
		}
		return out
	}

	session, coordination := shown(recordrelations.SessionKind), shown(recordrelations.CoordinationKind)
	for row := range session {
		if coordination[row] {
			t.Errorf("%s is shown for either kind alone", row)
		}
	}
	apart := maps.Clone(session)
	maps.Copy(apart, coordination)
	if both := shown(recordrelations.SessionKind, recordrelations.CoordinationKind); !maps.Equal(apart, both) {
		t.Errorf("rows for each kind alone = %v, for both = %v", apart, both)
	}
	for _, want := range []string{
		"task worker", "task scan", "worker details", "scan details", "decision details", "requirement workers_idle",
		"requirement scans_settled", "requirement user_input", "requirement decision", "requirement promotion",
	} {
		if !apart[want] {
			t.Errorf("the fixture shows no %s", want)
		}
	}
}

// A session that keeps a position in one of its views and has other rights by
// now gets no events of that view, and a gap for each kind that it lost.
func TestTheEpochOfAnotherViewSaysWhatIsWithheld(t *testing.T) {
	ctx, store := t.Context(), openTestDB(t)
	seedSession(t, store, "coord-1", "")
	wtx, err := store.BeginTx(ctx, nil)
	testutil.FailErr(t, "begin write", err)
	ledger, err := questionledgers.CurrentEpochTx(ctx, wtx)
	testutil.FailErr(t, "read the epoch of the store", err)
	views := map[string]string{}
	for _, basis := range questionledgers.CatalogPermissionBases() {
		views[basis], err = questionledgers.EnsureVisibilityBasisTx(ctx, wtx, "coord-1", ledger, basis)
		testutil.FailErr(t, "create the view "+basis, err)
	}
	testutil.FailErr(t, "commit", wtx.Commit())
	tx, err := store.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	testutil.FailErr(t, "begin read", err)
	defer func() { _ = tx.Rollback() }()

	filters := []string{""}
	for kind := range questionledgers.EventKindSpecs() {
		filters = append(filters, kind)
	}
	permissions := questionledgers.CatalogPermissionKinds()
	for mask := range 1 << len(permissions) {
		readable := map[recordrelations.Kind]bool{}
		for i, permission := range permissions {
			readable[recordrelations.Kind(permission)] = mask&(1<<i) != 0
		}
		own, _ := questionledgers.CanonicalBasis(func(kind string) bool { return readable[recordrelations.Kind(kind)] })
		rc := questionrelations.ReaderContext{Tx: tx, Reach: recordrelations.Reach{
			Topology: recordrelations.Topology{SessionID: "coord-1"}, Kinds: readable,
		}}
		for basis, epoch := range views {
			if basis == own {
				continue
			}
			var want []recordrelations.Incomplete
			for _, permission := range strings.Split(basis, ",") {
				if !readable[recordrelations.Kind(permission)] {
					want = append(want, recordrelations.Incomplete{Reason: recordrelations.ReasonWithheldKind, Subject: permission, Count: 1})
				}
			}
			for _, filter := range filters {
				equal := map[string]any{"epoch": epoch}
				if filter != "" {
					equal["kind"] = filter
				}
				rows, gaps, err := questionrelations.ReadEvents(ctx, rc, recordrelations.Request{Equal: equal})
				testutil.FailErr(t, "read events", err)
				if len(rows) != 0 || !slices.Equal(gaps, want) {
					t.Errorf("view %q read with %v, kind %q: rows %+v, gaps %+v, want none and %+v", basis, readable, filter, rows, gaps, want)
				}
			}
		}
	}
}
