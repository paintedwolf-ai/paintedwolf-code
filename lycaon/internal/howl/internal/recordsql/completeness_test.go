package recordsql

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/internal/sqlconn"
	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
	"modernc.org/sqlite"
)

func TestCompletenessRulesAndCoverageTable(t *testing.T) {
	ctx := t.Context()
	// Exercise every non-meta catalog relation against its completeness rule
	// (allowed reason + disallowed-reason failing control) and verify internal
	// statement, alias, root, and snapshot provenance alongside the 4 public
	// coverage columns. Uses stub readers for the shared contract.
	ruleReason := map[recordrelations.Completeness]recordrelations.IncompleteReason{
		recordrelations.DeliveryOnly:      recordrelations.ReasonBudget,
		recordrelations.RetainedBody:      recordrelations.ReasonUnrecordedHistory,
		recordrelations.LedgerWindow:      recordrelations.ReasonSettling,
		recordrelations.GitHistory:        recordrelations.ReasonShallowHistory,
		recordrelations.InventoryRevision: recordrelations.ReasonInventoryRevisionMoved,
	}
	disallowedReason := map[recordrelations.Completeness]recordrelations.IncompleteReason{
		recordrelations.DeliveryOnly:      recordrelations.ReasonShallowHistory,
		recordrelations.RetainedBody:      recordrelations.ReasonShallowHistory,
		recordrelations.LedgerWindow:      recordrelations.ReasonInventoryRevisionMoved,
		recordrelations.GitHistory:        recordrelations.ReasonSettling,
		recordrelations.InventoryRevision: recordrelations.ReasonShallowHistory,
	}
	seenRules := map[recordrelations.Completeness]bool{}
	testedRelations := 0

	for _, rel := range catalogRelations(t) {
		if rel.Name == recordrelations.Coverage || rel.Name == recordrelations.Diagnostics {
			continue
		}
		reason, ok := ruleReason[rel.Completeness]
		if !ok {
			t.Fatalf("untested completeness rule %q on %s", rel.Completeness, rel.Name)
		}
		badReason := disallowedReason[rel.Completeness]
		seenRules[rel.Completeness] = true
		testedRelations++

		t.Run(string(rel.Completeness)+"/"+string(rel.Name), func(t *testing.T) {
			rec := &recorded{calls: map[recordrelations.Name]int{}, reqs: map[recordrelations.Name][]recordrelations.Request{}}
			readers := fakeReaders(t, rec)
			v := reflect.ValueOf(readers).Elem()
			field := v.FieldByName(goName(string(rel.Name)))
			rowType := field.Type().Out(0).Elem()
			currentInc := []recordrelations.Incomplete{{Reason: reason, Subject: "sub-1", Count: 2}}
			field.Set(reflect.MakeFunc(field.Type(), func([]reflect.Value) []reflect.Value {
				row := reflect.New(rowType).Elem()
				for i := range row.NumField() {
					f := row.Field(i)
					if f.Kind() == reflect.String {
						f.SetString("x")
					} else if f.Kind() == reflect.Int64 {
						f.SetInt(1)
					}
				}
				rows := reflect.Append(reflect.MakeSlice(field.Type().Out(0), 0, 1), row)
				return []reflect.Value{rows, reflect.ValueOf(currentInc), reflect.Zero(field.Type().Out(2))}
			}))

			d := sqlite.NewPrivateDriver()
			m, err := Register(d)
			testutil.FailErr(t, "register", err)
			testutil.FailErr(t, "bind", m.Bind("main", readers))
			m.SetOrigin("main", "root-main", "records:root-main:g7")
			db, c, err := sqlconn.Open(ctx, d, ":memory:")
			testutil.FailErr(t, "open", err)
			t.Cleanup(func() { _ = c.Close(); _ = db.Close(); d.ReleasePrivateModules() })
			for _, list := range [](func() ([]schema.Object, error)){schema.Objects, schema.Records} {
				objects, err := list()
				testutil.FailErr(t, "objects", err)
				for _, o := range objects {
					if o.Kind == schema.Record {
						_, err := c.ExecContext(ctx, o.PhysicalSQL())
						testutil.FailErr(t, "declare "+o.Name, err)
					}
				}
			}

			query := "SELECT * FROM " + string(rel.Name)
			if ex := rel.Example(); ex != "" {
				query = ex
			}
			// Statement 1: incomplete read with allowed reason.
			m.BeginStatement(ctx, 1)
			n, err := drain(ctx, c, query)
			testutil.FailErr(t, query, err)
			if n < 1 {
				t.Fatalf("expected row from %s, got %d", query, n)
			}
			cov1 := m.StatementCoverage()
			m.End()
			if len(cov1) != 1 || cov1[0].Statement != 1 || cov1[0].Alias != "main" || cov1[0].RootID != "root-main" || cov1[0].Snapshot != "records:root-main:g7" ||
				cov1[0].Entry.Relation != rel.Name || cov1[0].Entry.Reason != reason || cov1[0].Entry.Subject != "sub-1" || cov1[0].Entry.Count != 2 {
				t.Fatalf("StatementCoverage = %+v", cov1)
			}

			// Statement 2: complete read of another relation does not clear statement 1's coverage.
			followUp := "SELECT * FROM system_info"
			if rel.Name == recordrelations.SystemInfo {
				followUp = "SELECT * FROM git_refs"
			}
			m.BeginStatement(ctx, 2)
			_, err = drain(ctx, c, followUp)
			testutil.FailErr(t, "complete follow-up", err)
			if got := m.StatementCoverage(); len(got) != 0 {
				t.Fatalf("complete follow-up reported coverage %+v", got)
			}
			m.End()

			// Statement 3: reading coverage returns statement 1's 4 public columns,
			// records originating provenance for authorization, and adds no incompleteness.
			m.BeginStatement(ctx, 3)
			row, err := firstRow(ctx, c, "SELECT relation, reason, subject, count FROM coverage", 4)
			testutil.FailErr(t, "read coverage", err)
			if got := m.StatementCoverage(); len(got) != 0 {
				t.Fatalf("reading coverage reported incompleteness %+v", got)
			}
			readOrigins := m.StatementCoverageReads()
			m.End()
			if row[0] != string(rel.Name) || row[1] != string(reason) || row[2] != "sub-1" || row[3] != int64(2) {
				t.Fatalf("coverage row = %v", row)
			}
			if len(readOrigins) != 1 || readOrigins[0].RootID != "root-main" || readOrigins[0].Snapshot != "records:root-main:g7" || readOrigins[0].Statement != 1 {
				t.Fatalf("StatementCoverageReads = %+v", readOrigins)
			}

			// Failing control: disallowed reason for this relation's completeness rule is rejected.
			currentInc = []recordrelations.Incomplete{{Reason: badReason, Subject: "bad", Count: 1}}
			m.BeginStatement(ctx, 4)
			if _, err := drain(ctx, c, query); err == nil {
				t.Fatalf("control failed: %s accepted disallowed reason %s", rel.Name, badReason)
			}
			m.End()
		})
	}
	if len(seenRules) != len(ruleReason) || testedRelations < len(ruleReason) {
		t.Fatalf("covered %d rules across %d relations, want %d rules", len(seenRules), testedRelations, len(ruleReason))
	}
}

func TestCoverageEmptySessionDiagnosticsAndErrors(t *testing.T) {
	ctx := t.Context()
	diagErr := errors.New("diagnostics reader failed")
	commitsErr := errors.New("commits reader failed")
	failDiag := false

	readers := &recordrelations.Readers{
		Diagnostics: func(context.Context, recordrelations.Request) ([]recordrelations.DiagnosticsRow, []recordrelations.Incomplete, error) {
			if failDiag {
				return nil, nil, diagErr
			}
			return []recordrelations.DiagnosticsRow{{Reason: "ok"}}, []recordrelations.Incomplete{{Reason: recordrelations.ReasonBudget, Subject: "diag", Count: 1}}, nil
		},
		GitCommits: func(context.Context, recordrelations.Request) ([]recordrelations.GitCommitsRow, []recordrelations.Incomplete, error) {
			return nil, nil, commitsErr
		},
	}

	d := sqlite.NewPrivateDriver()
	m, err := Register(d)
	testutil.FailErr(t, "register", err)
	testutil.FailErr(t, "bind", m.Bind("main", readers))
	db, c, err := sqlconn.Open(ctx, d, ":memory:")
	testutil.FailErr(t, "open", err)
	t.Cleanup(func() { _ = c.Close(); _ = db.Close(); d.ReleasePrivateModules() })
	for _, list := range [](func() ([]schema.Object, error)){schema.Objects, schema.Records} {
		objects, err := list()
		testutil.FailErr(t, "objects", err)
		for _, o := range objects {
			if o.Kind == schema.Record {
				_, err := c.ExecContext(ctx, o.PhysicalSQL())
				testutil.FailErr(t, "declare "+o.Name, err)
			}
		}
	}

	// Empty session coverage before any incomplete read.
	if got := m.SessionCoverage(); len(got) != 0 {
		t.Fatalf("empty SessionCoverage = %+v", got)
	}
	m.Begin(ctx)
	n, err := drain(ctx, c, "SELECT * FROM coverage")
	testutil.FailErr(t, "empty coverage", err)
	if n != 0 || m.Calls != 0 {
		t.Fatalf("empty coverage rows=%d calls=%d, want 0/0", n, m.Calls)
	}
	m.End()

	// Bound Diagnostics reader returns rows and records session coverage.
	m.Begin(ctx)
	row, err := firstRow(ctx, c, "SELECT reason FROM diagnostics", 1)
	testutil.FailErr(t, "diagnostics", err)
	if row[0] != "ok" {
		t.Fatalf("diagnostics row = %v", row)
	}
	m.End()
	if got := m.SessionCoverage(); len(got) != 1 || got[0].Entry.Relation != recordrelations.Diagnostics || got[0].Entry.Reason != recordrelations.ReasonBudget {
		t.Fatalf("SessionCoverage after diagnostics = %+v", got)
	}

	// Diagnostics reader error surfaces via Failure().
	failDiag = true
	m.Begin(ctx)
	if _, err := drain(ctx, c, "SELECT reason FROM diagnostics"); err == nil || !errors.Is(m.Failure(), diagErr) {
		t.Fatalf("diagnostics error: err=%v failure=%v", err, m.Failure())
	}
	m.End()

	// Default relation reader error surfaces via Failure().
	m.Begin(ctx)
	if _, err := drain(ctx, c, "SELECT sha FROM git_commits"); err == nil || !errors.Is(m.Failure(), commitsErr) {
		t.Fatalf("git_commits error: err=%v failure=%v", err, m.Failure())
	}
	m.End()

	// Delivery truncation records typed budget coverage for read relations and
	// exposes it through coverage with originating root/snapshot provenance.
	m.SetOrigin("main", "root-trunc", "records:root-trunc:g3")
	m.BeginStatement(ctx, 9)
	failDiag = false
	_, err = drain(ctx, c, "SELECT reason FROM diagnostics")
	testutil.FailErr(t, "diagnostics before truncation", err)
	added := m.RecordDeliveryTruncation("output_truncated")
	if len(added) != 1 || added[0].Statement != 9 || added[0].RootID != "root-trunc" || added[0].Snapshot != "records:root-trunc:g3" || added[0].Entry.Reason != recordrelations.ReasonBudget {
		t.Fatalf("RecordDeliveryTruncation = %+v", added)
	}
	m.End()
	if got := m.CoverageForAlias("main"); len(got) < 2 {
		t.Fatalf("CoverageForAlias(main) = %+v", got)
	}
	if got := m.CoverageForAlias("other"); len(got) != 0 {
		t.Fatalf("CoverageForAlias(other) = %+v, want empty", got)
	}

	// Saved view + grouped aggregate composition across records relations
	// (requires SQLITE_VTAB_INNOCUOUS under trusted_schema=OFF).
	_, err = c.ExecContext(ctx, "CREATE VIEW v_diag_counts AS SELECT reason, count(*) AS n FROM diagnostics GROUP BY reason")
	testutil.FailErr(t, "create saved view", err)
	m.BeginStatement(ctx, 10)
	row, err = firstRow(ctx, c, "SELECT reason, n FROM v_diag_counts", 2)
	testutil.FailErr(t, "query saved view", err)
	if row[0] != "ok" || row[1] != int64(1) {
		t.Fatalf("saved view row = %v", row)
	}
	if cov := m.StatementCoverage(); len(cov) != 1 || cov[0].Entry.Relation != recordrelations.Diagnostics || cov[0].Entry.Reason != recordrelations.ReasonBudget {
		t.Fatalf("saved view coverage = %+v", cov)
	}
	m.End()
}
