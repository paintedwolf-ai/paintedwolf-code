package shell

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
)

// These tests verify the shared record-completeness contract across
// recordrelations, recordsql, and howl/shell using stub readers; concrete
// domain readers are owned by their respective feature packages.

func testCompletenessReaders(incomplete []recordrelations.Incomplete, rows []recordrelations.GitCommitsRow) *recordrelations.Readers {
	return &recordrelations.Readers{
		GitCommits: func(context.Context, recordrelations.Request) ([]recordrelations.GitCommitsRow, []recordrelations.Incomplete, error) {
			return rows, incomplete, nil
		},
		GitRefs: func(context.Context, recordrelations.Request) ([]recordrelations.GitRefsRow, []recordrelations.Incomplete, error) {
			return []recordrelations.GitRefsRow{{Name: "refs/heads/main", Kind: "branch", Sha: "abc", IsHead: 1}}, nil, nil
		},
	}
}

func assertStructuredGap(t *testing.T, label string, res Result, wantRoot string, wantRel recordrelations.Name, wantReason recordrelations.IncompleteReason) {
	t.Helper()
	if res.Status != 3 || !res.IncompleteEvidence || !res.Partial() {
		t.Fatalf("%s: status=%d incomplete=%v partial=%v", label, res.Status, res.IncompleteEvidence, res.Partial())
	}
	var sawCov bool
	for _, c := range res.Coverage {
		if c.Relation == wantRel && c.Reason == wantReason && c.Count >= 1 {
			sawCov = true
			break
		}
	}
	if !sawCov {
		t.Fatalf("%s: cov=%+v, want %s/%s", label, res.Coverage, wantRel, wantReason)
	}
	var sawEvidence bool
	for _, ev := range res.Evidence {
		if ev.Relation == string(wantRel) && ev.Reason == string(wantReason) {
			if wantRoot != "" && ev.Root != wantRoot {
				t.Fatalf("%s: evidence root=%q, want %q (%+v)", label, ev.Root, wantRoot, ev)
			}
			if ev.Snapshot == "" {
				t.Fatalf("%s: evidence missing snapshot identity (%+v)", label, ev)
			}
			sawEvidence = true
			break
		}
	}
	if !sawEvidence {
		t.Fatalf("%s: evidence=%+v, want %s/%s", label, res.Evidence, wantRel, wantReason)
	}
}

var testCompletenessCommitRows = []recordrelations.GitCommitsRow{
	{Sha: "abc", AuthorTime: "2026-01-01T00:00:00Z", CommitTime: "2026-01-01T00:00:00Z", Subject: "init", ParentCount: 0},
	{Sha: "def", AuthorTime: "2026-01-02T00:00:00Z", CommitTime: "2026-01-02T00:00:00Z", Subject: "next", ParentCount: 1},
}

// Partialness composes through plain queries, scalar and grouped aggregates,
// NOT EXISTS, LEFT JOIN, TEMP views, saved persistent views, and output forms,
// asserting structured evidence and coverage without searching stderr prose.
func TestRecordCompletenessComposesAndBindsToStatement(t *testing.T) {
	ctx := t.Context()
	shallow := []recordrelations.Incomplete{{Reason: recordrelations.ReasonShallowHistory, Subject: "main", Count: 1}}

	routes := []struct {
		name string
		sql  string
	}{
		{"plain", "SELECT sha FROM git_commits"},
		{"scalar-aggregate", "SELECT count(*) FROM git_commits"},
		{"grouped-aggregate", "SELECT parent_count, count(*) FROM git_commits GROUP BY parent_count"},
		{"not-exists", "SELECT 1 WHERE NOT EXISTS (SELECT 1 FROM git_commits WHERE sha = 'missing')"},
		{"left-join", "SELECT r.name, c.sha FROM git_refs r LEFT JOIN git_commits c ON c.sha = 'missing'"},
		{"temp-view", "CREATE TEMP VIEW v AS SELECT sha FROM git_commits; SELECT sha FROM v"},
		{"saved-view", "CREATE VIEW saved_v AS SELECT sha FROM git_commits; SELECT sha FROM saved_v"},
	}

	for _, rt := range routes {
		t.Run("incomplete/"+rt.name, func(t *testing.T) {
			h := graphHost(t)
			h.records = testCompletenessReaders(shallow, testCompletenessCommitRows)
			res, err := Run(ctx, Invocation{
				Args: []string{mainPath, rt.sql}, Broker: h, Budget: h, OperationID: "sd05-inc",
				AdmitWrite: func(context.Context, Write) error { return nil },
				Stdout:     io.Discard, Stderr: io.Discard,
			})
			testutil.FailErr(t, rt.name, err)
			assertStructuredGap(t, "incomplete "+rt.name, res, "rootA", recordrelations.GitCommits, recordrelations.ReasonShallowHistory)
		})

		t.Run("control-complete/"+rt.name, func(t *testing.T) {
			h := graphHost(t)
			h.records = testCompletenessReaders(nil, testCompletenessCommitRows)
			res, err := Run(ctx, Invocation{
				Args: []string{mainPath, rt.sql}, Broker: h, Budget: h, OperationID: "sd05-ok",
				AdmitWrite: func(context.Context, Write) error { return nil },
				Stdout:     io.Discard, Stderr: io.Discard,
			})
			testutil.FailErr(t, rt.name, err)
			if res.Status != 0 || res.IncompleteEvidence || res.Partial() || len(res.Coverage) != 0 {
				t.Fatalf("complete control %s: status=%d partial=%v cov=%+v", rt.name, res.Status, res.IncompleteEvidence, res.Coverage)
			}
			for _, ev := range res.Evidence {
				if ev.Reason != "" {
					t.Fatalf("complete control %s recorded incomplete evidence %+v", rt.name, ev)
				}
			}
		})
	}

	for _, flag := range []string{"-json", "-csv", "-line"} {
		t.Run("output-form/"+flag, func(t *testing.T) {
			h := graphHost(t)
			h.records = testCompletenessReaders(shallow, testCompletenessCommitRows)
			var stdout bytes.Buffer
			res, err := Run(ctx, Invocation{
				Args: []string{flag, mainPath, "SELECT sha FROM git_commits"}, Broker: h, Budget: h, OperationID: "sd05-fmt-" + flag,
				AdmitWrite: func(context.Context, Write) error { return nil },
				Stdout:     &stdout, Stderr: io.Discard,
			})
			testutil.FailErr(t, flag, err)
			assertStructuredGap(t, "output-form "+flag, res, "rootA", recordrelations.GitCommits, recordrelations.ReasonShallowHistory)
			if !strings.Contains(stdout.String(), "abc") {
				t.Fatalf("output-form %s stdout=%q, want committed row data", flag, stdout.String())
			}
		})
	}

	t.Run("statement-binding", func(t *testing.T) {
		h := graphHost(t)
		h.records = testCompletenessReaders(shallow, testCompletenessCommitRows)
		res, err := Run(ctx, Invocation{
			Args: []string{mainPath, "SELECT sha FROM git_commits; SELECT name FROM git_refs"}, Broker: h, Budget: h, OperationID: "sd05-bind",
			AdmitWrite: func(context.Context, Write) error { return nil },
			Stdout:     io.Discard, Stderr: io.Discard,
		})
		testutil.FailErr(t, "statement-binding", err)
		assertStructuredGap(t, "statement-binding", res, "rootA", recordrelations.GitCommits, recordrelations.ReasonShallowHistory)
	})
}

// Real cut delivery (complete reader truncated by the renderer) produces typed
// ReasonBudget coverage and structured evidence, and grouped aggregates + saved
// views preserve completeness across git relations in root workspaces.
func TestRecordCompletenessRealCutDeliveryAndPerRuleComposition(t *testing.T) {
	ctx := t.Context()

	t.Run("real-cut-delivery-produces-budget-coverage", func(t *testing.T) {
		many := make([]recordrelations.GitCommitsRow, maxRows+5)
		for i := range many {
			many[i] = recordrelations.GitCommitsRow{Sha: fmt.Sprintf("sha-%04d", i), Subject: "row"}
		}
		h := graphHost(t)
		h.records = testCompletenessReaders(nil, many)
		res, err := Run(ctx, Invocation{
			Args: []string{mainPath, "SELECT sha FROM git_commits"}, Broker: h, Budget: h, OperationID: "sd05-cut",
			AdmitWrite: func(context.Context, Write) error { return nil },
			Stdout:     io.Discard, Stderr: io.Discard,
		})
		testutil.FailErr(t, "cut delivery", err)
		if !res.OutputTruncated {
			t.Fatalf("expected OutputTruncated=true, got %+v", res)
		}
		assertStructuredGap(t, "cut delivery", res, "rootA", recordrelations.GitCommits, recordrelations.ReasonBudget)

		// Control: complete record result within maxRows produces no budget coverage.
		h2 := graphHost(t)
		h2.records = testCompletenessReaders(nil, testCompletenessCommitRows)
		res2, err := Run(ctx, Invocation{
			Args: []string{mainPath, "SELECT sha FROM git_commits"}, Broker: h2, Budget: h2, OperationID: "sd05-uncut",
			AdmitWrite: func(context.Context, Write) error { return nil },
			Stdout:     io.Discard, Stderr: io.Discard,
		})
		testutil.FailErr(t, "uncut control", err)
		if res2.Status != 0 || res2.OutputTruncated || len(res2.Coverage) != 0 {
			t.Fatalf("uncut control: status=%d trunc=%v cov=%+v", res2.Status, res2.OutputTruncated, res2.Coverage)
		}
	})

	t.Run("saved-view-grouped-aggregate", func(t *testing.T) {
		h := graphHost(t)
		h.records = testCompletenessReaders([]recordrelations.Incomplete{{Reason: recordrelations.ReasonShallowHistory, Subject: "main", Count: 1}}, testCompletenessCommitRows)
		res, err := Run(ctx, Invocation{
			Args:   []string{mainPath, "CREATE VIEW v_commits_by_parents AS SELECT parent_count, count(*) AS n FROM git_commits GROUP BY parent_count; SELECT parent_count, n FROM v_commits_by_parents"},
			Broker: h, Budget: h, OperationID: "sd05-saved-group",
			AdmitWrite: func(context.Context, Write) error { return nil },
			Stdout:     io.Discard, Stderr: io.Discard,
		})
		testutil.FailErr(t, "saved-view-grouped-aggregate", err)
		assertStructuredGap(t, "saved-view-grouped-aggregate", res, "rootA", recordrelations.GitCommits, recordrelations.ReasonShallowHistory)
	})
}

type perRootBroker struct {
	*testHost
	byRoot map[string]*recordrelations.Readers
}

func (b *perRootBroker) Open(ctx context.Context, op string, ro bool) (*Lease, error) {
	l, err := b.testHost.Open(ctx, op, ro)
	if err != nil {
		return nil, err
	}
	if r, ok := b.byRoot[l.RootID]; ok {
		l.RecordReaders = r
	}
	return l, nil
}

// Attached root gaps keep their own root and snapshot identity through
// reporting and later coverage reads, never misattributing a peer gap to main
// and enforcing broker authorization when the peer is revoked.
func TestRecordCompletenessAttachedRootProvenanceAndAuthorization(t *testing.T) {
	ctx := t.Context()
	shallow := []recordrelations.Incomplete{{Reason: recordrelations.ReasonShallowHistory, Subject: "peer-branch", Count: 1}}

	h := graphHost(t)
	broker := &perRootBroker{
		testHost: h,
		byRoot: map[string]*recordrelations.Readers{
			"rootA": testCompletenessReaders(nil, testCompletenessCommitRows),
			"rootB": testCompletenessReaders(shallow, testCompletenessCommitRows),
		},
	}

	res, err := Run(ctx, Invocation{
		Args:   []string{mainPath, "ATTACH '/db/peer.db' AS peer; SELECT sha FROM peer.git_commits"},
		Broker: broker, Budget: h, OperationID: "sd05-attach-peer",
		AdmitWrite: func(context.Context, Write) error { return nil },
		Stdout:     io.Discard, Stderr: io.Discard,
	})
	testutil.FailErr(t, "attached peer read", err)
	assertStructuredGap(t, "attached peer", res, "rootB", recordrelations.GitCommits, recordrelations.ReasonShallowHistory)
	for _, ev := range res.Evidence {
		if ev.Relation == string(recordrelations.GitCommits) && ev.Reason != "" && ev.Root != "rootB" {
			t.Fatalf("peer gap misattributed to root %q: %+v", ev.Root, ev)
		}
	}

	// Authorization control: revoking rootB blocks follow-up reads on peer.
	hRev := graphHost(t)
	brokerRev := &perRootBroker{
		testHost: hRev,
		byRoot: map[string]*recordrelations.Readers{
			"rootA": testCompletenessReaders(nil, testCompletenessCommitRows),
			"rootB": {
				GitCommits: func(context.Context, recordrelations.Request) ([]recordrelations.GitCommitsRow, []recordrelations.Incomplete, error) {
					hRev.blocked["rootB"] = true
					return testCompletenessCommitRows, shallow, nil
				},
			},
		},
	}
	_, revErr := Run(ctx, Invocation{
		Args:   []string{mainPath, "ATTACH '/db/peer.db' AS peer; SELECT sha FROM peer.git_commits; SELECT name FROM peer.git_refs"},
		Broker: brokerRev, Budget: hRev, OperationID: "sd05-attach-revoked",
		AdmitWrite: func(context.Context, Write) error { return nil },
		Stdout:     io.Discard, Stderr: io.Discard,
	})
	if revErr == nil {
		t.Fatal("control failed: revoked peer root allowed follow-up read")
	}
}

// A Git gap recorded under an attached root alias reaches records.coverage
// across distinct database aliases while keeping graph coverage separate,
// preserving distinct statement-scoped read snapshots, and blocking both data
// and counts when the originating root is revoked before delivery.
func TestRecordCompletenessCrossAliasCoverageAndRevocation(t *testing.T) {
	ctx := t.Context()
	shallow := []recordrelations.Incomplete{{Reason: recordrelations.ReasonShallowHistory, Subject: "HEAD", Count: 1}}

	h := graphHost(t)
	h.roots["/db/records.db"] = "rootR"
	broker := &perRootBroker{
		testHost: h,
		byRoot: map[string]*recordrelations.Readers{
			"rootA": testCompletenessReaders(nil, testCompletenessCommitRows),
			"rootB": testCompletenessReaders(shallow, testCompletenessCommitRows),
			"rootR": {},
		},
	}

	var stdout bytes.Buffer
	s, err := openWorkspace(ctx, Invocation{
		Broker: broker, Budget: h, OperationID: "sd05-cross-alias-coverage",
		AdmitWrite: func(context.Context, Write) error { return nil },
		Stdout:     &stdout, Stderr: io.Discard,
	}, mainPath, false)
	testutil.FailErr(t, "open session", err)
	s.opts.format = format{mode: "list", sep: "|"}
	t.Cleanup(func() { _ = s.close(ctx) })

	// Attach peer root (Git tables) and rec (records.db with four-column record coverage).
	testutil.FailErr(t, "attach peer and rec", s.script(ctx, strings.NewReader("ATTACH '/db/peer.db' AS peer; ATTACH '/db/records.db' AS rec;")))
	_, err = s.store.c.ExecContext(ctx, "DROP TABLE rec.coverage; CREATE VIRTUAL TABLE rec.coverage USING "+schema.RecordModule)
	testutil.FailErr(t, "bind rec.coverage as record virtual table", err)

	// Two unversioned reads of peer.git_commits must produce two distinct
	// statement-scoped read snapshots under rootB.
	testutil.FailErr(t, "peer read 1", s.script(ctx, strings.NewReader("SELECT sha FROM peer.git_commits;")))
	testutil.FailErr(t, "peer read 2", s.script(ctx, strings.NewReader("SELECT sha FROM peer.git_commits;")))
	snaps := map[string]bool{}
	for _, ev := range s.result.Evidence {
		if ev.Root == "rootB" && ev.Relation == string(recordrelations.GitCommits) && ev.Reason == string(recordrelations.ReasonShallowHistory) {
			snaps[ev.Snapshot] = true
		}
	}
	if len(snaps) != 2 {
		t.Fatalf("expected 2 distinct statement-scoped snapshots for two peer reads, got %v (evidence=%+v)", snaps, s.result.Evidence)
	}

	// Reading rec.coverage exposes peer's gaps across the database boundary
	// with the four public columns and includes rootB in evidence.
	stdout.Reset()
	evBefore := len(s.result.Evidence)
	testutil.FailErr(t, "read rec.coverage", s.script(ctx, strings.NewReader("SELECT relation, reason, subject, count FROM rec.coverage;")))
	lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	if len(lines) != 2 || lines[0] != "git_commits|shallow_history|HEAD|1" || lines[1] != "git_commits|shallow_history|HEAD|1" {
		t.Fatalf("rec.coverage output = %q, want 2 cross-alias git_commits rows", stdout.String())
	}
	var sawPeerInCoverageEv int
	for _, ev := range s.result.Evidence[evBefore:] {
		if ev.Root == "rootB" && ev.Relation == string(recordrelations.GitCommits) && snaps[ev.Snapshot] {
			sawPeerInCoverageEv++
		}
	}
	if sawPeerInCoverageEv != 2 {
		t.Fatalf("rec.coverage evidence missing originating rootB snapshots: %+v", s.result.Evidence[evBefore:])
	}

	// Graph coverage on main stays completely separate from record coverage.
	stdout.Reset()
	testutil.FailErr(t, "read main graph coverage", s.script(ctx, strings.NewReader("SELECT count(*) FROM main.coverage;")))
	if strings.Contains(stdout.String(), "git_commits") {
		t.Fatalf("graph main.coverage leaked record coverage: %q", stdout.String())
	}

	// Revoking rootB blocks both data and count queries against rec.coverage
	// before delivery, with zero bytes written to stdout.
	h.blocked["rootB"] = true
	for _, q := range []string{
		"SELECT relation, reason, subject, count FROM rec.coverage;",
		"SELECT count(*) FROM rec.coverage;",
	} {
		stdout.Reset()
		if qErr := s.script(ctx, strings.NewReader(q)); qErr == nil {
			t.Fatalf("revoked rootB leaked through %q: stdout=%q", q, stdout.String())
		}
		if stdout.Len() != 0 {
			t.Fatalf("revoked rootB wrote stdout before failing on %q: %q", q, stdout.String())
		}
	}
}

// Unqualified coverage reads with an attached records entry resolve via
// structured bindings (never assuming main), fail closed on unresolved
// authority, and block revoked origin data and counts even after the
// originating peer is detached.
func TestRecordCompletenessUnqualifiedAttachedCoverageAndRevocation(t *testing.T) {
	ctx := t.Context()
	shallow := []recordrelations.Incomplete{{Reason: recordrelations.ReasonShallowHistory, Subject: "HEAD", Count: 1}}

	h := graphHost(t)
	h.roots["/db/records.db"] = "rootR"
	broker := &perRootBroker{
		testHost: h,
		byRoot: map[string]*recordrelations.Readers{
			"rootA": testCompletenessReaders(nil, testCompletenessCommitRows),
			"rootB": testCompletenessReaders(shallow, testCompletenessCommitRows),
			"rootR": {},
		},
	}

	var stdout bytes.Buffer
	s, err := openWorkspace(ctx, Invocation{
		Broker: broker, Budget: h, OperationID: "sd05-unqualified-coverage",
		AdmitWrite: func(context.Context, Write) error { return nil },
		Stdout:     &stdout, Stderr: io.Discard,
	}, mainPath, false)
	testutil.FailErr(t, "open session", err)
	s.opts.format = format{mode: "list", sep: "|"}
	t.Cleanup(func() { _ = s.close(ctx) })

	testutil.FailErr(t, "attach peer and rec", s.script(ctx, strings.NewReader("ATTACH '/db/peer.db' AS peer; ATTACH '/db/records.db' AS rec;")))
	_, err = s.store.c.ExecContext(ctx, "DROP TABLE main.coverage; DROP TABLE rec.coverage; CREATE VIRTUAL TABLE rec.coverage USING "+schema.RecordModule)
	testutil.FailErr(t, "bind unqualified rec.coverage", err)
	delete(s.store.policy.Objects, "coverage")

	// Record a peer gap, then detach peer so SessionCoverage is the sole carrier of rootB.
	testutil.FailErr(t, "peer read + detach", s.script(ctx, strings.NewReader("SELECT sha FROM peer.git_commits; DETACH peer;")))

	// Unqualified coverage reads succeed while rootB is authorized.
	stdout.Reset()
	testutil.FailErr(t, "unqualified coverage read", s.script(ctx, strings.NewReader("SELECT relation, reason, subject, count FROM coverage;")))
	if strings.TrimSpace(stdout.String()) != "git_commits|shallow_history|HEAD|1" {
		t.Fatalf("unqualified coverage output = %q", stdout.String())
	}
	stdout.Reset()
	testutil.FailErr(t, "unqualified coverage count", s.script(ctx, strings.NewReader("SELECT count(*) FROM coverage;")))
	if strings.TrimSpace(stdout.String()) != "1" {
		t.Fatalf("unqualified coverage count = %q, want 1", stdout.String())
	}

	// Revoking rootB blocks both unqualified data and count reads before delivery.
	h.blocked["rootB"] = true
	for _, q := range []string{
		"SELECT relation, reason, subject, count FROM coverage;",
		"SELECT count(*) FROM coverage;",
	} {
		stdout.Reset()
		if qErr := s.script(ctx, strings.NewReader(q)); qErr == nil {
			t.Fatalf("revoked rootB leaked through unqualified %q: stdout=%q", q, stdout.String())
		}
		if stdout.Len() != 0 {
			t.Fatalf("revoked rootB wrote stdout on unqualified %q: %q", q, stdout.String())
		}
	}

	// Fail closed when rec's lease authority is missing.
	delete(h.blocked, "rootB")
	recLease := s.store.leases["rec"]
	delete(s.store.leases, "rec")
	stdout.Reset()
	if qErr := s.script(ctx, strings.NewReader("SELECT count(*) FROM coverage;")); qErr == nil {
		s.store.leases["rec"] = recLease
		t.Fatalf("missing rec lease did not fail closed: stdout=%q", stdout.String())
	}
	s.store.leases["rec"] = recLease
}

type ruleMatrixCase struct {
	rule    recordrelations.Completeness
	rel     recordrelations.Name
	table   string
	col     string
	reason  recordrelations.IncompleteReason
	readers func(inc []recordrelations.Incomplete) *recordrelations.Readers
}

func bindRecordsTablesOnMain(t *testing.T, ctx context.Context, s *session) {
	t.Helper()
	recs, err := schema.Records()
	testutil.FailErr(t, "schema.Records", err)
	for _, o := range recs {
		if o.Kind != schema.Record || o.Name == "coverage" {
			continue
		}
		_, err = s.store.c.ExecContext(ctx, "DROP TABLE IF EXISTS main."+o.Name)
		testutil.FailErr(t, "drop main."+o.Name, err)
		_, err = s.store.c.ExecContext(ctx, "CREATE VIRTUAL TABLE main."+o.Name+" USING "+schema.RecordModule)
		testutil.FailErr(t, "create main."+o.Name, err)
		o.Records = false
		s.store.policy.Objects[o.Name] = o
	}
}

func runRuleMatrixMode(t *testing.T, ctx context.Context, tc ruleMatrixCase, complete bool) {
	t.Helper()
	mode := "incomplete"
	var inc []recordrelations.Incomplete
	if complete {
		mode = "complete"
	} else {
		inc = []recordrelations.Incomplete{{Reason: tc.reason, Subject: "sub", Count: 1}}
	}
	queries := []struct {
		name string
		sql  string
	}{
		{"count", fmt.Sprintf("SELECT count(*) FROM %s;", tc.table)},
		{"grouped-aggregate", fmt.Sprintf("SELECT %s, count(*) FROM %s GROUP BY %s;", tc.col, tc.table, tc.col)},
		{"not-exists", fmt.Sprintf("SELECT 1 WHERE NOT EXISTS (SELECT 1 FROM %s WHERE %s = 'missing');", tc.table, tc.col)},
		{"left-join", fmt.Sprintf("WITH probe(k) AS (VALUES('x')) SELECT p.k, r.%s FROM probe p LEFT JOIN %s r ON r.%s = p.k;", tc.col, tc.table, tc.col)},
		{"saved-view", fmt.Sprintf("CREATE VIEW v_%s_%s AS SELECT %s FROM %s; SELECT * FROM v_%s_%s;", tc.rule, mode, tc.col, tc.table, tc.rule, mode)},
	}
	if rel, ok := recordrelations.Lookup(tc.table); ok && rel.Persistable {
		queries = append(queries, struct{ name, sql string }{"saved-copy", fmt.Sprintf("CREATE TABLE copied AS SELECT %s FROM %s;", tc.col, tc.table)})
	}
	for _, q := range queries {
		h := graphHost(t)
		h.records = tc.readers(inc)
		in := Invocation{
			Args:        []string{mainPath, q.sql},
			Broker:      h,
			Budget:      h,
			OperationID: "sd05-matrix-" + q.name,
			AdmitWrite:  func(context.Context, Write) error { return nil },
			Stdout:      io.Discard,
			Stderr:      io.Discard,
		}
		opts, err := Parse(in.Args)
		testutil.FailErr(t, "parse "+q.name, err)
		s, err := openWorkspace(ctx, in, opts.Operand, opts.ReadOnly)
		testutil.FailErr(t, "open "+q.name, err)
		bindRecordsTablesOnMain(t, ctx, s)
		res, err := runOpenedSession(ctx, in, s, opts)
		testutil.FailErr(t, q.name, err)
		if q.name == "saved-copy" && (len(res.Commits) != 1 || res.Commits[0].Partial == complete) {
			t.Fatalf("%s: commit = %+v, want partial %t", tc.rule, res.Commits, !complete)
		}
		if complete {
			if res.Status != 0 || res.IncompleteEvidence || res.OutputTruncated || len(res.Coverage) != 0 {
				t.Fatalf("%s/%s complete: status=%d partial=%v cut=%v cov=%+v", tc.rule, q.name, res.Status, res.IncompleteEvidence, res.OutputTruncated, res.Coverage)
			}
		} else {
			if res.OutputTruncated {
				t.Fatalf("%s/%s stored incompleteness must not set OutputTruncated", tc.rule, q.name)
			}
			assertStructuredGap(t, string(tc.rule)+"/"+q.name, res, "rootA", tc.rel, tc.reason)
		}
	}

	h := graphHost(t)
	h.records = tc.readers(inc)
	r, err := OpenReader(ctx, Invocation{Args: []string{mainPath}, Broker: h, Budget: h})
	testutil.FailErr(t, "OpenReader", err)
	t.Cleanup(func() { _ = r.Close() })
	bindRecordsTablesOnMain(t, ctx, r.s)
	cur, err := r.Execute(fmt.Sprintf("SELECT %s FROM %s", tc.col, tc.table), Parameters{})
	testutil.FailErr(t, "Execute cursor", err)
	row, err := cur.Next()
	testutil.FailErr(t, "Next cursor", err)
	if len(row) != 1 {
		t.Fatalf("%s/cursor row=%v", tc.rule, row)
	}
	if complete {
		if cur.Status() != 0 || cur.Incomplete() || len(cur.Coverage()) != 0 {
			t.Fatalf("%s/cursor complete: status=%d inc=%v cov=%+v", tc.rule, cur.Status(), cur.Incomplete(), cur.Coverage())
		}
	} else if cur.Status() != 3 || !cur.Incomplete() || len(cur.Coverage()) != 1 || cur.Coverage()[0].Reason != tc.reason {
		t.Fatalf("%s/cursor incomplete: status=%d inc=%v cov=%+v", tc.rule, cur.Status(), cur.Incomplete(), cur.Coverage())
	}
	testutil.FailErr(t, "Close cursor", cur.Close())
}

// Complete A05 rule × composition matrix: exercises both complete and
// incomplete inputs for every registered completeness rule through count,
// grouped aggregation, NOT EXISTS, LEFT JOIN, saved view, and cursor, while
// distinguishing stored incompleteness from genuine delivery cuts.
func TestRecordCompletenessAllRulesMatrix(t *testing.T) {
	ctx := t.Context()
	cases := []ruleMatrixCase{
		{
			rule: recordrelations.GitHistory, rel: recordrelations.GitCommits, table: "git_commits", col: "sha", reason: recordrelations.ReasonShallowHistory,
			readers: func(inc []recordrelations.Incomplete) *recordrelations.Readers {
				return &recordrelations.Readers{GitCommits: func(context.Context, recordrelations.Request) ([]recordrelations.GitCommitsRow, []recordrelations.Incomplete, error) {
					return testCompletenessCommitRows, inc, nil
				}}
			},
		},
		{
			rule: recordrelations.DeliveryOnly, rel: recordrelations.Diagnostics, table: "diagnostics", col: "reason", reason: recordrelations.ReasonBudget,
			readers: func(inc []recordrelations.Incomplete) *recordrelations.Readers {
				return &recordrelations.Readers{Diagnostics: func(context.Context, recordrelations.Request) ([]recordrelations.DiagnosticsRow, []recordrelations.Incomplete, error) {
					return []recordrelations.DiagnosticsRow{{Reason: "ok", Stage: "s", Relation: "git_commits"}}, inc, nil
				}}
			},
		},
		{
			rule: recordrelations.RetainedBody, rel: recordrelations.Messages, table: "messages", col: "message_id", reason: recordrelations.ReasonUnrecordedHistory,
			readers: func(inc []recordrelations.Incomplete) *recordrelations.Readers {
				return &recordrelations.Readers{Messages: func(context.Context, recordrelations.Request) ([]recordrelations.MessagesRow, []recordrelations.Incomplete, error) {
					return []recordrelations.MessagesRow{{MessageId: "m1", Role: "user", CreatedAt: "2026-01-01T00:00:00Z", Body: "hi"}}, inc, nil
				}}
			},
		},
		{
			rule: recordrelations.LedgerWindow, rel: recordrelations.SourceChanges, table: "source_changes", col: "path", reason: recordrelations.ReasonSettling,
			readers: func(inc []recordrelations.Incomplete) *recordrelations.Readers {
				return &recordrelations.Readers{SourceChanges: func(context.Context, recordrelations.Request) ([]recordrelations.SourceChangesRow, []recordrelations.Incomplete, error) {
					return []recordrelations.SourceChangesRow{{Seq: 1, Epoch: "e1", Path: "a.go", Actor: "agent", EffectKind: "write"}}, inc, nil
				}}
			},
		},
		{
			rule: recordrelations.InventoryRevision, rel: recordrelations.ScanAccounting, table: "scan_accounting('s1', 'rev1')", col: "group_id", reason: recordrelations.ReasonInventoryRevisionMoved,
			readers: func(inc []recordrelations.Incomplete) *recordrelations.Readers {
				return &recordrelations.Readers{ScanAccounting: func(context.Context, recordrelations.Request) ([]recordrelations.ScanAccountingRow, []recordrelations.Incomplete, error) {
					return []recordrelations.ScanAccountingRow{{GroupId: "g1", Status: "ok"}}, inc, nil
				}}
			},
		},
		{
			rule: recordrelations.HostSnapshot, rel: recordrelations.SystemInfo, table: "system_info", col: "os", reason: recordrelations.ReasonUnobserved,
			readers: func(inc []recordrelations.Incomplete) *recordrelations.Readers {
				return &recordrelations.Readers{SystemInfo: func(context.Context, recordrelations.Request) ([]recordrelations.SystemInfoRow, []recordrelations.Incomplete, error) {
					return []recordrelations.SystemInfoRow{{Os: "linux"}}, inc, nil
				}}
			},
		},
	}

	for _, tc := range cases {
		t.Run(string(tc.rule), func(t *testing.T) {
			t.Run("complete", func(t *testing.T) { runRuleMatrixMode(t, ctx, tc, true) })
			t.Run("incomplete", func(t *testing.T) { runRuleMatrixMode(t, ctx, tc, false) })
		})
	}
}

// Cursor lifecycle isolation: zero delivery without prefetch, prefetch capture
// without counting delivered rows, first row, early close, drain, next
// statement isolation, and hidden-versus-missing rows.
func TestRecordCompletenessCursorAndHiddenRows(t *testing.T) {
	ctx := t.Context()
	shallow := []recordrelations.Incomplete{{Reason: recordrelations.ReasonShallowHistory, Subject: "main", Count: 1}}

	t.Run("cursor-lifecycle-isolation", func(t *testing.T) {
		h := graphHost(t)
		h.records = testCompletenessReaders(shallow, testCompletenessCommitRows)
		r, err := OpenReader(ctx, Invocation{Args: []string{mainPath}, Broker: h, Budget: h})
		testutil.FailErr(t, "OpenReader", err)
		t.Cleanup(func() { _ = r.Close() })

		// Zero delivery: closing before any Next never counts as delivered rows,
		// and if prefetch already stepped the cursor, its coverage must be bound.
		cur0, err := r.Execute("SELECT sha FROM git_commits", Parameters{})
		testutil.FailErr(t, "Execute zero-delivery", err)
		if r.s.delivered != 0 {
			t.Fatalf("zero-delivery delivered=%d, want 0", r.s.delivered)
		}
		if prefetched := r.s.records.StatementCoverage(); len(prefetched) > 0 && (!cur0.Incomplete() || cur0.Status() != 3 || len(cur0.Coverage()) != len(prefetched)) {
			t.Fatalf("lost prefetch coverage: prefetched=%+v cursor status=%d incomplete=%v cov=%+v", prefetched, cur0.Status(), cur0.Incomplete(), cur0.Coverage())
		}
		testutil.FailErr(t, "Close zero-delivery", cur0.Close())

		// Zero delivered rows from a filtered incomplete read still reports status 3.
		curEmpty, err := r.Execute("SELECT sha FROM git_commits WHERE sha = 'missing'", Parameters{})
		testutil.FailErr(t, "Execute zero-row-incomplete", err)
		emptyRow, err := curEmpty.Next()
		testutil.FailErr(t, "Next zero-row-incomplete", err)
		if emptyRow != nil || r.s.delivered != 0 || curEmpty.Status() != 3 || !curEmpty.Incomplete() || len(curEmpty.Coverage()) != 1 {
			t.Fatalf("zero-row incomplete: row=%v delivered=%d status=%d incomplete=%v cov=%+v", emptyRow, r.s.delivered, curEmpty.Status(), curEmpty.Incomplete(), curEmpty.Coverage())
		}
		testutil.FailErr(t, "Close zero-row-incomplete", curEmpty.Close())

		// First row and early close: status 3 and coverage bind from the first step.
		cur1, err := r.Execute("SELECT sha FROM git_commits", Parameters{})
		testutil.FailErr(t, "Execute first-row", err)
		row, err := cur1.Next()
		testutil.FailErr(t, "Next first-row", err)
		if len(row) != 1 || row[0] != "abc" || cur1.Status() != 3 || !cur1.Incomplete() || len(cur1.Coverage()) != 1 {
			t.Fatalf("first row: row=%v status=%d incomplete=%v cov=%+v", row, cur1.Status(), cur1.Incomplete(), cur1.Coverage())
		}
		testutil.FailErr(t, "Close early", cur1.Close())
		if cur1.Status() != 3 || !cur1.Incomplete() || len(cur1.Coverage()) != 1 {
			t.Fatalf("early close lost status 3: status=%d cov=%+v", cur1.Status(), cur1.Coverage())
		}

		// Drain: reading every row to EOF preserves status 3 and coverage.
		curDrain, err := r.Execute("SELECT sha FROM git_commits", Parameters{})
		testutil.FailErr(t, "Execute drain", err)
		var drained int
		for {
			rrow, rerr := curDrain.Next()
			testutil.FailErr(t, "Next drain", rerr)
			if rrow == nil {
				break
			}
			drained++
		}
		if drained != 2 || curDrain.Status() != 3 || !curDrain.Incomplete() || len(curDrain.Coverage()) != 1 {
			t.Fatalf("drained cursor: rows=%d status=%d cov=%+v", drained, curDrain.Status(), curDrain.Coverage())
		}
		testutil.FailErr(t, "Close drain", curDrain.Close())

		// Next statement isolation: a complete statement reports status 0.
		cur2, err := r.Execute("SELECT name FROM git_refs", Parameters{})
		testutil.FailErr(t, "Execute complete", err)
		_, err = cur2.Next()
		testutil.FailErr(t, "Next complete", err)
		if cur2.Status() != 0 || cur2.Incomplete() || len(cur2.Coverage()) != 0 {
			t.Fatalf("complete cursor: status=%d incomplete=%v cov=%+v", cur2.Status(), cur2.Incomplete(), cur2.Coverage())
		}
		testutil.FailErr(t, "Close complete", cur2.Close())
	})

	t.Run("hidden-versus-missing", func(t *testing.T) {
		h := graphHost(t)
		h.records = testCompletenessReaders(nil, nil)
		res, err := Run(ctx, Invocation{
			Args: []string{mainPath, "SELECT sha FROM git_commits"}, Broker: h, Budget: h, OperationID: "sd05-hidden",
			AdmitWrite: func(context.Context, Write) error { return nil },
			Stdout:     io.Discard, Stderr: io.Discard,
		})
		testutil.FailErr(t, "hidden", err)
		if res.Status != 0 || res.IncompleteEvidence || len(res.Coverage) != 0 {
			t.Fatalf("hidden rows: status=%d partial=%v cov=%+v", res.Status, res.IncompleteEvidence, res.Coverage)
		}

		h.records = testCompletenessReaders([]recordrelations.Incomplete{{Reason: recordrelations.ReasonLedgerUnavailable, Subject: "main", Count: 1}}, nil)
		res, err = Run(ctx, Invocation{
			Args: []string{mainPath, "SELECT sha FROM git_commits"}, Broker: h, Budget: h, OperationID: "sd05-missing",
			AdmitWrite: func(context.Context, Write) error { return nil },
			Stdout:     io.Discard, Stderr: io.Discard,
		})
		testutil.FailErr(t, "missing", err)
		assertStructuredGap(t, "missing visible evidence", res, "rootA", recordrelations.GitCommits, recordrelations.ReasonLedgerUnavailable)
	})
}
