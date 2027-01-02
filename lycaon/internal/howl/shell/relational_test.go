package shell

import (
	"context"
	"errors"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/lycaon/lycaon/internal/howl/hardening"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Each root supplies only the relations the planner actually demanded. Never
// hand SQLite all the fixtures and infer which inputs it needed from output.
type queryLedger struct {
	*testHost
	loads  []string
	rows   int64
	onLoad func(context.Context)
}
type querySource struct {
	ledger *queryLedger
	root   string
}

func (h *queryLedger) Open(ctx context.Context, path string, ro bool) (*Lease, error) {
	l, err := h.testHost.Open(ctx, path, ro)
	if err == nil {
		l.Source = querySource{h, l.RootID}
		l.Memory = true
	}
	return l, err
}
func (q querySource) Load(ctx context.Context, names []string) (relation.Snapshot, error) {
	h := q.ledger
	h.loads = append(h.loads, q.root+"."+strings.Join(names, "+"))
	if h.onLoad != nil {
		h.onLoad(ctx)
	}
	tables := map[string][][]any{}
	for _, name := range names {
		rows, ok := h.facts[name]
		if !ok {
			return relation.Snapshot{}, errors.New("unexpected demand: " + name)
		}
		tables[name] = rows
		tables["coverage"] = append(tables["coverage"], []any{"a.py", name, int64(1), int64(len(rows)), int64(0)})
		h.rows += int64(len(rows) + 1)
	}
	return relation.Snapshot{ID: q.root + "-snapshot", Tables: tables}, ctx.Err()
}
func measuredSession(t *testing.T) (*session, *queryLedger, *strings.Builder) {
	t.Helper()
	h := &queryLedger{testHost: graphHost(t)}
	h.facts["calls"] = append(h.facts["calls"], []any{"work", "done", "a.py", int64(7), int64(1), "t", "w", "d", int64(1), "returned", "python"})
	h.facts["definitions"] = [][]any{
		{"x", "x", "a.x", "function", "a.py", int64(2), int64(0), "python", nil, "v1"},
		{"w", "work", "a.work", "function", "a.py", int64(6), int64(0), "python", nil, "v1"},
		{"d", "done", "a.done", "function", "a.py", int64(9), int64(0), "python", nil, "v1"},
	}
	var out strings.Builder
	s, err := openWorkspace(t.Context(), Invocation{Broker: h, Budget: h, Stdout: &out, Stderr: io.Discard}, mainPath, true)
	testutil.FailErr(t, "open workspace", err)
	t.Cleanup(func() {
		if err := s.close(t.Context()); err != nil {
			t.Error(err)
		}
		if files, err := os.ReadDir(h.dir); err != nil || len(files) != 0 {
			t.Errorf("unexpected workspace files %v: %v", files, err)
		}
	})
	s.opts = Options{format: format{mode: "list", sep: "|"}}
	return s, h, &out
}

func TestManagedRelationLedger(t *testing.T) {
	const join = "SELECT c.caller,d.name FROM calls c JOIN definitions d ON c.callee_id=d.id ORDER BY c.line"
	const window = "SELECT name,row_number() OVER w,lag(name,1,'-') OVER w,sum(line) OVER w FROM definitions WINDOW w AS (PARTITION BY path ORDER BY line)"
	const both = "rootA.calls+definitions"
	for _, tc := range []struct {
		label, query, want, loads string
		columns                   int
	}{
		{"join", join, "x|work\nwork|done\n", both, 0},
		{"window", window + " ORDER BY line", "x|1|-|2\nwork|2|x|8\ndone|3|work|17\n", "rootA.definitions", 0},
		{"union", "SELECT caller FROM calls UNION SELECT name FROM definitions ORDER BY 1", "done\nwork\nx\n", both, 0},
		{"union-all", "SELECT caller FROM calls UNION ALL SELECT name FROM definitions ORDER BY 1", "done\nwork\nwork\nx\nx\n", both, 0},
		{"intersect", "SELECT callee FROM calls INTERSECT SELECT name FROM definitions ORDER BY 1", "done\nwork\n", both, 0},
		{"except", "SELECT name FROM definitions EXCEPT SELECT callee FROM calls ORDER BY 1", "x\n", both, 0},
		{"window-set", "SELECT caller,row_number() OVER(ORDER BY line) FROM calls UNION SELECT name,row_number() OVER(ORDER BY line) FROM definitions ORDER BY 2", "x|1\nwork|2\ndone|3\n", both, 0},
		{"recursive", "WITH RECURSIVE chain(id) AS (SELECT id FROM definitions WHERE name='x' UNION SELECT c.callee_id FROM calls c JOIN chain ON c.caller_id=chain.id) SELECT id FROM chain ORDER BY id", "d\nw\nx\n", both, 0},
		{"attached", "ATTACH '/db/peer.db' AS p; SELECT d.name FROM p.definitions d JOIN main.calls c ON d.id=c.callee_id ORDER BY c.line", "work\ndone\n", "rootA.calls rootB.definitions", 0},
		{"explain", "EXPLAIN " + join, "", "", 8},
		{"plan", "EXPLAIN QUERY PLAN " + window, "", "", 4},
		{"constant", "SELECT 1", "1\n", "", 0},
	} {
		t.Run(tc.label, func(t *testing.T) {
			s, h, out := measuredSession(t)
			err := s.script(t.Context(), strings.NewReader(tc.query))
			work := s.module.Work()
			slices.Sort(h.loads)
			var observed, expected []string
			for _, src := range s.result.Evidence {
				if src.Relation == "workspace" {
					continue
				}
				if src.Snapshot != src.Root+"-snapshot" || src.Reason != "" {
					t.Fatalf("evidence %+v", src)
				}
				observed = append(observed, src.Root+"."+src.Relation)
			}
			for _, group := range strings.Fields(tc.loads) {
				root, rels, _ := strings.Cut(group, ".")
				for _, name := range strings.Split(rels, "+") {
					expected = append(expected, root+"."+name)
				}
			}
			t.Logf("sql=%s loads=%v evidence=%v work=%+v", tc.query, h.loads, observed, work)
			if err != nil || s.result.Partial() || !slices.Equal(h.loads, strings.Fields(tc.loads)) || !slices.Equal(observed, expected) || work.Validated != h.rows || (work.Visited > 0) != (tc.loads != "") {
				t.Fatalf("unexpected query settlement %+v err=%v", s.result, err)
			}
			if tc.columns == 0 {
				if out.String() != tc.want {
					t.Fatalf("rows %q want %q", out.String(), tc.want)
				}
				return
			}
			for row := range strings.Lines(out.String()) {
				fields := strings.Split(strings.TrimSuffix(row, "\n"), "|")
				if _, err := strconv.Atoi(fields[0]); err != nil || len(fields) != tc.columns {
					t.Fatalf("invalid plan row %q", row)
				}
			}
			if out.Len() == 0 {
				t.Fatal("no plan")
			}
		})
	}
}

func TestInstructionLimitRecovery(t *testing.T) {
	// Keep the production wall deadline off the critical path. Only the
	// driver's instruction callbacks can interrupt these runnable queries.
	synctest.Test(t, checkInstructionLimitRecovery)
}

func checkInstructionLimitRecovery(t *testing.T) {
	s, h, out := measuredSession(t)
	err := s.script(t.Context(), strings.NewReader("WITH RECURSIVE chain(n) AS (SELECT line FROM calls UNION ALL SELECT n+1 FROM chain) SELECT max(n) FROM chain"))
	var limit *hardening.Limit
	if !errors.As(err, &limit) || limit.Instructions == 0 || out.Len() != 0 || !slices.Equal(h.loads, []string{"rootA.calls"}) {
		t.Fatalf("interrupted output=%q err=%v", out.String(), err)
	}
	if err := s.script(t.Context(), strings.NewReader("SELECT caller FROM calls ORDER BY line")); err != nil || out.String() != "x\nwork\n" || s.module.Work().Hits != 1 || len(h.loads) != 1 {
		t.Fatalf("recovery output=%q work=%+v err=%v", out.String(), s.module.Work(), err)
	}
}
