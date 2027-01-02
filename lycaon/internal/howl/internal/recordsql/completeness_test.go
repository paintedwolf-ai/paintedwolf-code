package recordsql

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"testing"

	"modernc.org/sqlite"

	"github.com/lycaon/lycaon/internal/howl/internal/sqlconn"
	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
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
		recordrelations.HostSnapshot:      recordrelations.ReasonUnobserved,
	}
	disallowedReason := map[recordrelations.Completeness]recordrelations.IncompleteReason{
		recordrelations.DeliveryOnly:      recordrelations.ReasonShallowHistory,
		recordrelations.RetainedBody:      recordrelations.ReasonShallowHistory,
		recordrelations.LedgerWindow:      recordrelations.ReasonInventoryRevisionMoved,
		recordrelations.GitHistory:        recordrelations.ReasonSettling,
		recordrelations.InventoryRevision: recordrelations.ReasonShallowHistory,
		recordrelations.HostSnapshot:      recordrelations.ReasonShallowHistory,
	}
	seenRules := map[recordrelations.Completeness]bool{}
	testedRelations := 0

	for _, rel := range catalogRelations(t) {
		if rel.Name == recordrelations.Coverage {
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
			fieldStr := fakeFieldString(t)
			currentInc := []recordrelations.Incomplete{{Reason: reason, Subject: "sub-1", Count: 2}}
			hasFileText := len(rel.FileText) > 0
			field.Set(reflect.MakeFunc(field.Type(), func(args []reflect.Value) []reflect.Value {
				if hasFileText {
					args[1].Interface().(recordrelations.Request).ShowsFileText(recordrelations.FileText{RootID: "r1", Path: "a.go", Text: "x"})
				}
				row := reflect.New(rowType).Elem()
				for i := range row.NumField() {
					f := row.Field(i)
					if f.Kind() == reflect.String {
						f.SetString(fieldStr(rel.Name, rowType.Field(i).Name))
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

func TestCoverageOfEmptySessionsAndReaderErrors(t *testing.T) {
	ctx := t.Context()
	pricingErr := errors.New("pricing reader failed")
	commitsErr := errors.New("commits reader failed")
	failPricing := false

	readers := &recordrelations.Readers{
		CostPricing: func(context.Context, recordrelations.Request) ([]recordrelations.CostPricingRow, []recordrelations.Incomplete, error) {
			if failPricing {
				return nil, nil, pricingErr
			}
			return []recordrelations.CostPricingRow{{Source: "ok"}}, []recordrelations.Incomplete{{Reason: recordrelations.ReasonBudget, Subject: "pricing", Count: 1}}, nil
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

	// A bound reader returns rows and records session coverage.
	m.Begin(ctx)
	row, err := firstRow(ctx, c, "SELECT source FROM cost_pricing", 1)
	testutil.FailErr(t, "pricing", err)
	if row[0] != "ok" {
		t.Fatalf("pricing row = %v", row)
	}
	m.End()
	if got := m.SessionCoverage(); len(got) != 1 || got[0].Entry.Relation != recordrelations.CostPricing || got[0].Entry.Reason != recordrelations.ReasonBudget {
		t.Fatalf("SessionCoverage after pricing = %+v", got)
	}

	// A reader error surfaces via Failure().
	failPricing = true
	m.Begin(ctx)
	if _, err := drain(ctx, c, "SELECT source FROM cost_pricing"); err == nil || !errors.Is(m.Failure(), pricingErr) {
		t.Fatalf("pricing error: err=%v failure=%v", err, m.Failure())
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
	failPricing = false
	_, err = drain(ctx, c, "SELECT source FROM cost_pricing")
	testutil.FailErr(t, "pricing before truncation", err)
	added := m.RecordDeliveryTruncation("output_truncated")
	if len(added) != 1 || added[0].Statement != 9 || added[0].RootID != "root-trunc" || added[0].Snapshot != "records:root-trunc:g3" || added[0].Entry.Reason != recordrelations.ReasonBudget {
		t.Fatalf("RecordDeliveryTruncation = %+v", added)
	}
	m.End()
	if got := m.SessionCoverage(); len(got) < 2 {
		t.Fatalf("SessionCoverage = %+v", got)
	}

	// Saved view + grouped aggregate composition across records relations
	// (requires SQLITE_VTAB_INNOCUOUS under trusted_schema=OFF).
	_, err = c.ExecContext(ctx, "CREATE VIEW v_pricing_counts AS SELECT source, count(*) AS n FROM cost_pricing GROUP BY source")
	testutil.FailErr(t, "create saved view", err)
	m.BeginStatement(ctx, 10)
	row, err = firstRow(ctx, c, "SELECT source, n FROM v_pricing_counts", 2)
	testutil.FailErr(t, "query saved view", err)
	if row[0] != "ok" || row[1] != int64(1) {
		t.Fatalf("saved view row = %v", row)
	}
	if cov := m.StatementCoverage(); len(cov) != 1 || cov[0].Entry.Relation != recordrelations.CostPricing || cov[0].Entry.Reason != recordrelations.ReasonBudget {
		t.Fatalf("saved view coverage = %+v", cov)
	}
	m.End()
}

// A Git gap recorded under an attached root alias must reach records.coverage
// across distinct database aliases, keeping the four public columns unchanged
// and preserving each originating root and distinct read snapshot.
func TestCrossDatabaseCoverageAcrossDistinctAliases(t *testing.T) {
	ctx := t.Context()
	d := &sqlite.Driver{}
	m, err := Register(d)
	testutil.FailErr(t, "register", err)
	name := t.Name()
	sql.Register(name, d)
	db, err := sql.Open(name, ":memory:")
	testutil.FailErr(t, "open", err)
	t.Cleanup(func() { testutil.FailErr(t, "close db", db.Close()) })
	c, err := db.Conn(ctx)
	testutil.FailErr(t, "conn", err)
	t.Cleanup(func() { testutil.FailErr(t, "close conn", c.Close()) })

	// main hosts records.db relations (including four-column coverage); peer
	// hosts root Git relations under a distinct database alias.
	records, err := schema.Records()
	testutil.FailErr(t, "schema records", err)
	for _, o := range records {
		_, err = c.ExecContext(ctx, o.PhysicalSQL())
		testutil.FailErr(t, "create records "+o.Name, err)
	}
	_, err = c.ExecContext(ctx, "ATTACH DATABASE ':memory:' AS peer")
	testutil.FailErr(t, "attach peer", err)
	roots, err := schema.Objects()
	testutil.FailErr(t, "schema objects", err)
	for _, o := range roots {
		if o.Kind != schema.Record {
			continue
		}
		_, err = c.ExecContext(ctx, "CREATE VIRTUAL TABLE peer."+o.Name+" USING "+schema.RecordModule)
		testutil.FailErr(t, "create peer "+o.Name, err)
	}

	testutil.FailErr(t, "bind main", m.Bind("main", &recordrelations.Readers{}))
	testutil.FailErr(t, "bind peer", m.Bind("peer", &recordrelations.Readers{
		GitCommits: func(context.Context, recordrelations.Request) ([]recordrelations.GitCommitsRow, []recordrelations.Incomplete, error) {
			return []recordrelations.GitCommitsRow{{Sha: "abc"}}, []recordrelations.Incomplete{{
				Reason:  recordrelations.ReasonShallowHistory,
				Subject: "HEAD",
				Count:   1,
			}}, nil
		},
	}))
	m.SetOrigin("main", "root-records", "")
	m.SetOrigin("peer", "root-peer", "")

	// Two unversioned Git reads on peer must carry distinct statement-scoped snapshots.
	m.BeginStatement(ctx, 1)
	_, err = drain(ctx, c, "SELECT sha FROM peer.git_commits")
	testutil.FailErr(t, "peer read 1", err)
	cov1 := m.StatementCoverage()
	m.End()

	m.BeginStatement(ctx, 2)
	_, err = drain(ctx, c, "SELECT sha FROM peer.git_commits")
	testutil.FailErr(t, "peer read 2", err)
	cov2 := m.StatementCoverage()
	m.End()

	// A versioned read preserves its actual read identity.
	m.SetOrigin("peer", "root-peer", "git:oid:abc123")
	m.BeginStatement(ctx, 3)
	_, err = drain(ctx, c, "SELECT sha FROM peer.git_commits")
	testutil.FailErr(t, "peer read 3", err)
	cov3 := m.StatementCoverage()
	m.End()

	if len(cov1) != 1 || len(cov2) != 1 || len(cov3) != 1 {
		t.Fatalf("unexpected coverage counts: %d %d %d", len(cov1), len(cov2), len(cov3))
	}
	if cov1[0].Snapshot == cov2[0].Snapshot || cov1[0].Snapshot != "records:root-peer:stmt:1" || cov2[0].Snapshot != "records:root-peer:stmt:2" {
		t.Fatalf("unversioned reads did not get distinct statement-scoped snapshots: %q vs %q", cov1[0].Snapshot, cov2[0].Snapshot)
	}
	if cov3[0].Snapshot != "git:oid:abc123" {
		t.Fatalf("versioned read lost actual read identity: %q", cov3[0].Snapshot)
	}

	// Reading main.coverage (records DB alias) exposes peer's gaps across the
	// database boundary with the four public columns and full internal provenance.
	m.BeginStatement(ctx, 4)
	rows, err := c.QueryContext(ctx, "SELECT relation, reason, subject, count FROM main.coverage")
	testutil.FailErr(t, "query main.coverage", err)
	defer func() { testutil.FailErr(t, "close coverage rows", rows.Close()) }()
	var gotCount int
	for rows.Next() {
		var rel, reason, subject string
		var count int64
		testutil.FailErr(t, "scan coverage", rows.Scan(&rel, &reason, &subject, &count))
		if rel != string(recordrelations.GitCommits) || reason != string(recordrelations.ReasonShallowHistory) || subject != "HEAD" || count != 1 {
			t.Fatalf("unexpected coverage row: (%q, %q, %q, %d)", rel, reason, subject, count)
		}
		gotCount++
	}
	testutil.FailErr(t, "coverage rows err", rows.Err())
	if gotCount != 3 {
		t.Fatalf("main.coverage returned %d rows across database boundary, want 3", gotCount)
	}
	reads := m.StatementCoverageReads()
	if len(reads) != 3 || reads[0].Alias != "peer" || reads[0].RootID != "root-peer" || reads[0].Snapshot != "records:root-peer:stmt:1" || reads[1].Snapshot != "records:root-peer:stmt:2" || reads[2].Snapshot != "git:oid:abc123" {
		t.Fatalf("StatementCoverageReads lost cross-alias provenance: %+v", reads)
	}
	m.End()
}
