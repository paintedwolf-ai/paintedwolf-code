package shell

import (
	"bytes"
	"database/sql/driver"
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/internal/sqlconn"
	"github.com/lycaon/lycaon/internal/testutil"
)

// The only uncertain site has alternatives B and C, both spelled f.
// A has the same spelling but a different qualified identity.
func callLedger(t *testing.T, kind string) *testHost {
	t.Helper()
	h := graphHost(t)
	h.facts["calls"] = nil
	h.facts["definitions"] = [][]any{
		{"a", "f", "one.f", "function", "a.py", int64(1), int64(1), "python", nil, "v1"},
		{"b", "f", "two.f", "function", "a.py", int64(2), int64(1), "python", nil, "v1"},
		{"c", "f", "two.f", "function", "a.py", int64(3), int64(1), "python", nil, "v1"},
	}
	complete, bounded := int64(0), int64(1)
	var omitted driver.Value
	switch kind {
	case "complete":
		complete = 1
		omitted = int64(0)
	case "unknown_result_use":
		h.facts["calls"] = [][]any{{"run", "one.f", "a.py", int64(4), nil, "site", "caller", "a", int64(1), "unknown", "python"}}
	case "unresolved_target", "ambiguous_target":
		if kind == "unresolved_target" {
			bounded = 0
		}
		h.facts["unresolved_calls"] = [][]any{{"site", "caller", "f", "a.py", int64(4), int64(1), kind, bounded, nil, nil, nil}}
		h.facts["call_candidates"] = [][]any{{"site", "b", "lexical"}, {"site", "c", "lexical"}}
	default:
		t.Fatalf("unknown fixture %s", kind)
	}
	if complete == 0 {
		h.facts["diagnostics"] = [][]any{{kind, "resolution", "calls", "python", "a.py", int64(4), int64(1), "site", nil, int64(1)}}
	}
	h.facts["coverage"] = [][]any{
		{"", "files", int64(1), int64(1), int64(0)},
		{"a.py", "calls", complete, int64(len(h.facts["calls"])), omitted},
		{"a.py", "definitions", int64(1), int64(3), int64(0)},
		{"a.py", "unresolved_calls", int64(1), int64(len(h.facts["unresolved_calls"])), int64(0)},
	}
	return h
}

func TestStatementCoverage(t *testing.T) {
	const count = "SELECT count(*) FROM calls"
	const notExists = "SELECT NOT EXISTS(SELECT 1 FROM calls)"
	const unrelated = " WHERE callee_id='a'"
	const intersects = " WHERE callee_id='c'"
	const filter = "SELECT callee FROM calls"
	const bounded = "ambiguous_target"
	const unbounded = "unresolved_target"
	const unknown = "unknown_result_use"
	for _, tc := range []struct{ name, fixture, sql, output, reason string }{
		{"genuine-zero", "complete", count, "0\n", ""},
		{"genuine-absence", "complete", notExists, "1\n", ""},
		{"incomplete-empty", bounded, filter, "", bounded},
		{"incomplete-zero", bounded, count, "0\n", bounded},
		{"negative", bounded, notExists, "1\n", bounded},
		{"exists", bounded, "SELECT EXISTS(SELECT 1 FROM calls)", "0\n", bounded},
		{"bounded-unrelated", bounded, count + unrelated, "0\n", ""},
		{"bounded-first", bounded, count + " WHERE callee_id='b'", "0\n", bounded},
		{"bounded-second", bounded, count + intersects, "0\n", bounded},
		{"unknown-target", unbounded, count + unrelated, "0\n", unbounded},
		{"alias", bounded, "SELECT count(*) FROM main.calls AS x WHERE x.callee='one.f'", "0\n", ""},
		{"qualified-duplicates", bounded, count + " WHERE callee='two.f'", "0\n", bounded},
		{"different-caller", unbounded, count + " WHERE caller_id='other'", "0\n", ""},
		{"constant", bounded, filter + " WHERE 'callee'='callee'", "", bounded},
		{"or", bounded, count + unrelated + " OR 0", "0\n", bounded},
		{"limit", bounded, count + " LIMIT 0", "", bounded},
		{"hidden-read", bounded, "SELECT 1 WHERE 1=0 AND EXISTS(SELECT 1 FROM calls)", "", bounded},
		{"hidden-case", bounded, "SELECT CASE WHEN 0 THEN (SELECT count(*) FROM calls) ELSE 7 END", "7\n", bounded},
		{"irrelevant-column", unknown, count, "1\n", ""},
		{"filter-column", unknown, count + " WHERE returned=0", "0\n", unknown},
		{"project-column", unknown, "SELECT result_use FROM calls", "unknown\n", unknown},
		{"batch", bounded, count + ";SELECT count(*) FROM unresolved_calls;SELECT 2", "0\n1\n2\n", bounded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := callLedger(t, tc.fixture)
			var stdout, stderr bytes.Buffer
			r, err := Run(t.Context(), Invocation{Broker: h, Budget: h, Args: []string{"-readonly", mainPath, tc.sql}, Stdout: &stdout, Stderr: &stderr})
			status := 0
			if tc.reason != "" {
				status = 3
			}
			t.Logf("SQL=%s status=%d evidence=%+v stderr=%q stdout=%q", tc.sql, r.Status, r.Evidence, stderr.String(), stdout.String())
			if err != nil || r.Status != status || r.IncompleteEvidence != (status == 3) || stdout.String() != tc.output || (stderr.Len() > 0) != (status == 3) || strings.Count(stderr.String(), "\n") > 1 {
				t.Fatalf("settlement %+v error %v", r, err)
			}
			verifyCallProof(t, r, tc.reason)
		})
	}
}
func verifyCallProof(t *testing.T, r Result, reason string) Source {
	t.Helper()
	for _, src := range r.Evidence {
		if src.Relation == "calls" {
			if src.Root != "rootA" || src.Snapshot != "pinned" || len(src.Digest) != 64 || src.Reason != reason {
				t.Fatalf("proof %+v want %q", src, reason)
			}
			return src
		}
	}
	t.Fatalf("no call proof %+v", r)
	return Source{}
}

func TestPersistEmptyCoverage(t *testing.T) {
	h := callLedger(t, "ambiguous_target")
	invoke(t, h, "report", 0, "a.py|calls|0|0|1\n", mainPath, "SELECT path,relation,complete,examined,omitted IS NULL FROM coverage WHERE complete=0")
	invoke(t, h, "diagnostic", 0, "ambiguous_target|resolution|calls|python|a.py|4|1|site\n", mainPath, "SELECT reason,stage,relation,lang,path,line,col,entity_id FROM diagnostics")
	for _, tc := range []struct {
		target, reason, label string
		status                int
	}{
		{"a", "", "complete", 0}, {"c", "ambiguous_target", "partial", 3},
	} {
		name := "empty_" + tc.target
		r := invoke(t, h, "save-"+name, tc.status, "", mainPath, fmt.Sprintf("CREATE TABLE %s AS SELECT caller FROM calls WHERE callee_id='%s'", name, tc.target))
		if len(r.Commits) != 1 || r.Commits[0].Partial != (tc.status == 3) {
			t.Fatalf("receipt %+v", r)
		}
		proof := verifyCallProof(t, r, tc.reason)
		t.Logf("target=%s status=%d generation=%d proof=%+v", tc.target, r.Status, r.Commits[0].Generation, proof)
		h.loads = 0
		read := invoke(t, h, "reopen-"+name, tc.status, "0\n", "-readonly", mainPath, "SELECT count(*) FROM "+name)
		if verifyCallProof(t, read, tc.reason) != proof || h.loads != 0 {
			t.Fatalf("lost receipt or refreshed source %+v loads=%d", read, h.loads)
		}
		invoke(t, h, "inspect-"+name, 0, tc.label+"|"+tc.reason+"|"+proof.Digest+"\n", "-readonly", mainPath, "SELECT coverage,reason,proof_digest FROM catalog.investigation_sources WHERE relation='calls' AND object_name='"+name+"'")
	}
	h.facts["coverage"][0][2] = int64(0)
	h.facts["coverage"] = append(h.facts["coverage"], []any{"", "calls", int64(0), int64(0), nil})
	h.facts["diagnostics"] = append(h.facts["diagnostics"], []any{"inventory_partial", "inventory", "calls", nil, nil, nil, nil, nil, nil, int64(1)})
	verifyCallProof(t, invoke(t, h, "missing", 3, "0\n", mainPath, "SELECT count(*) FROM calls WHERE callee_id='a'"), "inventory_partial")
	invoke(t, h, "incomplete-inventory", 3, "2\n", mainPath, "SELECT count(*) FROM diagnostics")
}

// SQLite folds a literal zero AND during parsing, before even resolving
// the table. Contrast that with a prepared read which executes no scan.
func TestFoldedAndUnvisitedReads(t *testing.T) {
	for _, tc := range []struct {
		predicate string
		reads     int
	}{{"0", 0}, {"1=0", 1}} {
		s, h, out := measuredSession(t)
		text := "SELECT 1 WHERE " + tc.predicate + " AND EXISTS(SELECT 1 FROM calls)"
		if err := s.script(t.Context(), strings.NewReader(text)); err != nil {
			testutil.FailErr(t, "script", err)
		}
		tokens, _, err := sqlconn.Lex(s.store.c, text)
		testutil.FailErr(t, "lex", err)
		p, err := s.store.policy.Compile(t.Context(), s.store.c, text, tokens)
		testutil.FailErr(t, "compile", err)
		t.Logf("sql=%s prepared=%v loads=%v work=%+v", text, p.Reads, h.loads, s.module.Work())
		if len(p.Reads) != tc.reads || len(h.loads) != tc.reads || len(s.result.Evidence) != tc.reads || s.module.Work().Visited != 0 || out.Len() != 0 {
			t.Fatalf("unexpected dependencies %+v", s.result)
		}
	}
}
