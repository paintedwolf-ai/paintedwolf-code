package shell

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
)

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

func assertShallowIncomplete(t *testing.T, label string, res Result, stderr string) {
	t.Helper()
	if res.Status != 3 || !res.IncompleteEvidence || !res.Partial() {
		t.Fatalf("%s: status=%d incomplete=%v partial=%v", label, res.Status, res.IncompleteEvidence, res.Partial())
	}
	if len(res.Coverage) != 1 || res.Coverage[0].Relation != recordrelations.GitCommits || res.Coverage[0].Reason != recordrelations.ReasonShallowHistory || res.Coverage[0].Subject != "main" || res.Coverage[0].Count != 1 {
		t.Fatalf("%s: cov=%+v", label, res.Coverage)
	}
	var sawEvidence bool
	for _, ev := range res.Evidence {
		if ev.Relation == string(recordrelations.GitCommits) && ev.Reason == string(recordrelations.ReasonShallowHistory) {
			sawEvidence = true
			break
		}
	}
	if !sawEvidence {
		t.Fatalf("%s: evidence=%+v, want git_commits/%s", label, res.Evidence, recordrelations.ReasonShallowHistory)
	}
	if !strings.Contains(stderr, string(recordrelations.ReasonShallowHistory)) {
		t.Fatalf("%s: stderr=%q, want reason token %q", label, stderr, recordrelations.ReasonShallowHistory)
	}
}

var testCompletenessCommitRows = []recordrelations.GitCommitsRow{
	{Sha: "abc", AuthorTime: "2026-01-01T00:00:00Z", CommitTime: "2026-01-01T00:00:00Z", Subject: "init", ParentCount: 0},
	{Sha: "def", AuthorTime: "2026-01-02T00:00:00Z", CommitTime: "2026-01-02T00:00:00Z", Subject: "next", ParentCount: 1},
}

// Partialness composes through scalar aggregates, NOT EXISTS, LEFT JOIN,
// saved views and output forms, and binds to statements.
// Control: the complete fixture returns status 0 on every route.
func TestRecordCompletenessComposesAndBindsToStatement(t *testing.T) {
	ctx := t.Context()
	shallow := []recordrelations.Incomplete{{Reason: recordrelations.ReasonShallowHistory, Subject: "main", Count: 1}}

	routes := []struct {
		name string
		sql  string
	}{
		{"plain", "SELECT sha FROM git_commits"},
		{"aggregate", "SELECT count(*) FROM git_commits"},
		{"not-exists", "SELECT 1 WHERE NOT EXISTS (SELECT 1 FROM git_commits WHERE sha = 'missing')"},
		{"left-join", "SELECT r.name, c.sha FROM git_refs r LEFT JOIN git_commits c ON c.sha = 'missing'"},
		{"temp-view", "CREATE TEMP VIEW v AS SELECT sha FROM git_commits; SELECT sha FROM v"},
	}

	for _, rt := range routes {
		t.Run("incomplete/"+rt.name, func(t *testing.T) {
			h := graphHost(t)
			h.records = testCompletenessReaders(shallow, testCompletenessCommitRows)
			var stderr bytes.Buffer
			res, err := Run(ctx, Invocation{
				Args: []string{mainPath, rt.sql}, Broker: h, Budget: h, OperationID: "sd05-inc",
				AdmitWrite: func(context.Context, Write) error { return nil },
				Stdout:     io.Discard, Stderr: &stderr,
			})
			testutil.FailErr(t, rt.name, err)
			assertShallowIncomplete(t, "incomplete "+rt.name, res, stderr.String())
		})

		t.Run("control-complete/"+rt.name, func(t *testing.T) {
			h := graphHost(t)
			h.records = testCompletenessReaders(nil, testCompletenessCommitRows)
			var stderr bytes.Buffer
			res, err := Run(ctx, Invocation{
				Args: []string{mainPath, rt.sql}, Broker: h, Budget: h, OperationID: "sd05-ok",
				AdmitWrite: func(context.Context, Write) error { return nil },
				Stdout:     io.Discard, Stderr: &stderr,
			})
			testutil.FailErr(t, rt.name, err)
			if res.Status != 0 || res.IncompleteEvidence || res.Partial() || len(res.Coverage) != 0 || stderr.Len() != 0 {
				t.Fatalf("complete control %s: status=%d partial=%v cov=%+v stderr=%q", rt.name, res.Status, res.IncompleteEvidence, res.Coverage, stderr.String())
			}
			for _, ev := range res.Evidence {
				if ev.Reason != "" {
					t.Fatalf("complete control %s recorded incomplete evidence %+v", rt.name, ev)
				}
			}
		})
	}

	// Output forms: json, csv, and line output preserve typed completeness
	// status, coverage, evidence, and reason token on stderr without prose matching.
	for _, flag := range []string{"-json", "-csv", "-line"} {
		t.Run("output-form/"+flag, func(t *testing.T) {
			h := graphHost(t)
			h.records = testCompletenessReaders(shallow, testCompletenessCommitRows)
			var stdout, stderr bytes.Buffer
			res, err := Run(ctx, Invocation{
				Args: []string{flag, mainPath, "SELECT sha FROM git_commits"}, Broker: h, Budget: h, OperationID: "sd05-fmt-" + flag,
				AdmitWrite: func(context.Context, Write) error { return nil },
				Stdout:     &stdout, Stderr: &stderr,
			})
			testutil.FailErr(t, flag, err)
			assertShallowIncomplete(t, "output-form "+flag, res, stderr.String())
			if !strings.Contains(stdout.String(), "abc") {
				t.Fatalf("output-form %s stdout=%q, want committed row data", flag, stdout.String())
			}
		})
	}

	// Statement binding: incomplete statement 1 followed by complete statement 2
	// keeps status 3 and statement 1's coverage and evidence.
	t.Run("statement-binding", func(t *testing.T) {
		h := graphHost(t)
		h.records = testCompletenessReaders(shallow, testCompletenessCommitRows)
		var stderr bytes.Buffer
		res, err := Run(ctx, Invocation{
			Args: []string{mainPath, "SELECT sha FROM git_commits; SELECT name FROM git_refs"}, Broker: h, Budget: h, OperationID: "sd05-bind",
			AdmitWrite: func(context.Context, Write) error { return nil },
			Stdout:     io.Discard, Stderr: &stderr,
		})
		testutil.FailErr(t, "statement-binding", err)
		assertShallowIncomplete(t, "statement-binding", res, stderr.String())
	})
}

// Python cursor early close preserves status 3, and rows hidden by role/scope
// stay distinct from failed reads inside visible scope.
func TestRecordCompletenessCursorAndHiddenRows(t *testing.T) {
	ctx := t.Context()
	shallow := []recordrelations.Incomplete{{Reason: recordrelations.ReasonShallowHistory, Subject: "main", Count: 1}}

	t.Run("cursor-lifecycle-isolation", func(t *testing.T) {
		h := graphHost(t)
		h.records = testCompletenessReaders(shallow, testCompletenessCommitRows)
		r, err := OpenReader(ctx, Invocation{Args: []string{mainPath}, Broker: h, Budget: h})
		testutil.FailErr(t, "OpenReader", err)
		t.Cleanup(func() { _ = r.Close() })

		// Zero delivery: closing before any Next never counts as delivered rows.
		cur0, err := r.Execute("SELECT sha FROM git_commits", Parameters{})
		testutil.FailErr(t, "Execute zero-delivery", err)
		if r.s.delivered != 0 {
			t.Fatalf("zero-delivery delivered=%d, want 0", r.s.delivered)
		}
		testutil.FailErr(t, "Close zero-delivery", cur0.Close())
		if r.s.delivered != 0 {
			t.Fatalf("zero-delivery after close delivered=%d, want 0", r.s.delivered)
		}

		// First row and early close: status 3 and coverage bind from the first step.
		cur1, err := r.Execute("SELECT sha FROM git_commits", Parameters{})
		testutil.FailErr(t, "Execute first-row", err)
		row, err := cur1.Next()
		testutil.FailErr(t, "Next first-row", err)
		if len(row) != 1 || row[0] != "abc" {
			t.Fatalf("first row = %v, want [abc]", row)
		}
		if cur1.Status() != 3 || !cur1.Incomplete() || len(cur1.Coverage()) != 1 {
			t.Fatalf("cursor after first fetch: status=%d incomplete=%v cov=%+v", cur1.Status(), cur1.Incomplete(), cur1.Coverage())
		}
		testutil.FailErr(t, "Close early", cur1.Close())
		if cur1.Status() != 3 || !cur1.Incomplete() || len(cur1.Coverage()) != 1 {
			t.Fatalf("cursor after early close lost status 3: status=%d cov=%+v", cur1.Status(), cur1.Coverage())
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
			t.Fatalf("drained cursor: rows=%d status=%d incomplete=%v cov=%+v", drained, curDrain.Status(), curDrain.Incomplete(), curDrain.Coverage())
		}
		testutil.FailErr(t, "Close drain", curDrain.Close())

		// Next statement isolation: a complete statement on the same reader reports status 0.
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
		if res.Status != 3 || !res.IncompleteEvidence || len(res.Coverage) != 1 || res.Coverage[0].Reason != recordrelations.ReasonLedgerUnavailable {
			t.Fatalf("missing visible evidence: status=%d partial=%v cov=%+v", res.Status, res.IncompleteEvidence, res.Coverage)
		}
	})
}
