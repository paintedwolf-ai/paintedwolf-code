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

// Partialness composes through scalar aggregates, NOT EXISTS, LEFT JOIN,
// saved views and Python cursors (including early close after one fetch).
// Control: the complete fixture returns status 0 on every route.
func TestRecordCompletenessComposesAndBindsToStatement(t *testing.T) {
	ctx := t.Context()

	makeReaders := func(incomplete []recordrelations.Incomplete, rows []recordrelations.GitCommitsRow) *recordrelations.Readers {
		return &recordrelations.Readers{
			GitCommits: func(context.Context, recordrelations.Request) ([]recordrelations.GitCommitsRow, []recordrelations.Incomplete, error) {
				return rows, incomplete, nil
			},
			GitRefs: func(context.Context, recordrelations.Request) ([]recordrelations.GitRefsRow, []recordrelations.Incomplete, error) {
				return []recordrelations.GitRefsRow{{Name: "refs/heads/main", Kind: "branch", Sha: "abc", IsHead: 1}}, nil, nil
			},
		}
	}

	commitRows := []recordrelations.GitCommitsRow{
		{Sha: "abc", AuthorTime: "2026-01-01T00:00:00Z", CommitTime: "2026-01-01T00:00:00Z", Subject: "init", ParentCount: 0},
		{Sha: "def", AuthorTime: "2026-01-02T00:00:00Z", CommitTime: "2026-01-02T00:00:00Z", Subject: "next", ParentCount: 1},
	}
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
			h.records = makeReaders(shallow, commitRows)
			var stderr bytes.Buffer
			res, err := Run(ctx, Invocation{
				Args: []string{mainPath, rt.sql}, Broker: h, Budget: h, OperationID: "sd05-inc",
				AdmitWrite: func(context.Context, Write) error { return nil },
				Stdout:     io.Discard, Stderr: &stderr,
			})
			testutil.FailErr(t, rt.name, err)
			if res.Status != 3 || !res.IncompleteEvidence || len(res.Coverage) == 0 || res.Coverage[0].Reason != recordrelations.ReasonShallowHistory {
				t.Fatalf("incomplete %s: status=%d partial=%v cov=%+v", rt.name, res.Status, res.IncompleteEvidence, res.Coverage)
			}
			if !strings.Contains(stderr.String(), "incomplete evidence: shallow_history") {
				t.Fatalf("incomplete %s stderr = %q, want shallow_history pointer", rt.name, stderr.String())
			}
		})

		t.Run("control-complete/"+rt.name, func(t *testing.T) {
			h := graphHost(t)
			h.records = makeReaders(nil, commitRows)
			res, err := Run(ctx, Invocation{
				Args: []string{mainPath, rt.sql}, Broker: h, Budget: h, OperationID: "sd05-ok",
				AdmitWrite: func(context.Context, Write) error { return nil },
				Stdout:     io.Discard, Stderr: io.Discard,
			})
			testutil.FailErr(t, rt.name, err)
			if res.Status != 0 || res.IncompleteEvidence || len(res.Coverage) != 0 {
				t.Fatalf("complete control %s: status=%d partial=%v cov=%+v", rt.name, res.Status, res.IncompleteEvidence, res.Coverage)
			}
		})
	}

	// Statement binding: incomplete statement 1 followed by complete statement 2
	// keeps status 3 and statement 1's coverage.
	t.Run("statement-binding", func(t *testing.T) {
		h := graphHost(t)
		h.records = makeReaders(shallow, commitRows)
		res, err := Run(ctx, Invocation{
			Args: []string{mainPath, "SELECT sha FROM git_commits; SELECT name FROM git_refs"}, Broker: h, Budget: h, OperationID: "sd05-bind",
			AdmitWrite: func(context.Context, Write) error { return nil },
			Stdout:     io.Discard, Stderr: io.Discard,
		})
		testutil.FailErr(t, "statement-binding", err)
		if res.Status != 3 || !res.IncompleteEvidence || len(res.Coverage) != 1 || res.Coverage[0].Relation != recordrelations.GitCommits {
			t.Fatalf("statement binding: status=%d partial=%v cov=%+v", res.Status, res.IncompleteEvidence, res.Coverage)
		}
	})

	// Python cursor route: fetching one row and closing early still reports status 3.
	t.Run("cursor-early-close", func(t *testing.T) {
		h := graphHost(t)
		h.records = makeReaders(shallow, commitRows)
		r, err := OpenReader(ctx, Invocation{Args: []string{mainPath}, Broker: h, Budget: h})
		testutil.FailErr(t, "OpenReader", err)
		t.Cleanup(func() { _ = r.Close() })
		cur, err := r.Execute("SELECT sha FROM git_commits", Parameters{})
		testutil.FailErr(t, "Execute", err)
		row, err := cur.Next()
		testutil.FailErr(t, "Next", err)
		if len(row) != 1 || row[0] != "abc" {
			t.Fatalf("first row = %v, want [abc]", row)
		}
		if cur.Status() != 3 || !cur.Incomplete() || len(cur.Coverage()) != 1 {
			t.Fatalf("cursor after first fetch: status=%d incomplete=%v cov=%+v", cur.Status(), cur.Incomplete(), cur.Coverage())
		}
		testutil.FailErr(t, "Close", cur.Close())
		if cur.Status() != 3 || !cur.Incomplete() {
			t.Fatalf("cursor after early close lost status 3: status=%d", cur.Status())
		}

		// Control: complete cursor reports status 0.
		cur2, err := r.Execute("SELECT name FROM git_refs", Parameters{})
		testutil.FailErr(t, "Execute complete", err)
		_, err = cur2.Next()
		testutil.FailErr(t, "Next complete", err)
		if cur2.Status() != 0 || cur2.Incomplete() {
			t.Fatalf("complete cursor: status=%d incomplete=%v", cur2.Status(), cur2.Incomplete())
		}
		testutil.FailErr(t, "Close complete", cur2.Close())
	})

	// Hidden vs missing: rows hidden by role/scope return 0 rows with status 0;
	// a failed read inside visible scope returns status 3.
	t.Run("hidden-versus-missing", func(t *testing.T) {
		h := graphHost(t)
		h.records = makeReaders(nil, nil)
		res, err := Run(ctx, Invocation{
			Args: []string{mainPath, "SELECT sha FROM git_commits"}, Broker: h, Budget: h, OperationID: "sd05-hidden",
			AdmitWrite: func(context.Context, Write) error { return nil },
			Stdout:     io.Discard, Stderr: io.Discard,
		})
		testutil.FailErr(t, "hidden", err)
		if res.Status != 0 || res.IncompleteEvidence || len(res.Coverage) != 0 {
			t.Fatalf("hidden rows: status=%d partial=%v cov=%+v", res.Status, res.IncompleteEvidence, res.Coverage)
		}

		h.records = makeReaders([]recordrelations.Incomplete{{Reason: recordrelations.ReasonLedgerUnavailable, Subject: "main", Count: 1}}, nil)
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
