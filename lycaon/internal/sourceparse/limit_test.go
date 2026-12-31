package sourceparse

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell"
	area "github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/sourceparse/testdata/grammar"
	"github.com/lycaon/lycaon/internal/testutil"
)

// capped is one program memory account shared by graph analysis and SQL.
type capped struct {
	mu                sync.Mutex
	limit, held, peak int64
}

func (b *capped) Reserve(_ context.Context, _ string, n int64) (func(), error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if n < 0 || b.held+n > b.limit {
		return nil, graph.ErrLimit
	}
	b.held += n
	b.peak = max(b.peak, b.held)
	return func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		b.held -= n
	}, nil
}

// share is graph analysis's part of the account. SQL also holds fixed
// image reservations, so limits are stepped across the graph's own peak.
type share struct {
	account    *capped
	held, peak atomic.Int64
}

func (g *share) Reserve(ctx context.Context, root string, n int64) (func(), error) {
	release, err := g.account.Reserve(ctx, root, n)
	if err != nil {
		return nil, err
	}
	g.peak.Store(max(g.peak.Load(), g.held.Add(n)))
	return func() { g.held.Add(-n); release() }, nil
}

type limitRun struct {
	status        int
	incomplete    bool
	kind          shell.ErrorKind
	rows          []string
	peak, parses  int64
	held, retired int64
	graphPeak     int64
}

// runWithin answers one read with a fresh cache and parser, so every run
// pays the same cold work and leaves nothing charged behind.
func runWithin(t *testing.T, w workspace, limit int64, sql string) limitRun {
	t.Helper()
	budget := &capped{limit: limit}
	retained := &capped{limit: 1 << 40}
	cache := graph.NewCacheWithBudget(retained)
	p := New()
	ctx, parses := countParses(t.Context())
	analysis := &share{account: budget}
	r := inventory{area.Inventory{Scope: area.Scope{Project: "app", Session: "session", Actor: "owner"}, Roots: []area.Root{{ID: "fixture", Label: "sample", Visible: true, Authority: "visible"}}}}
	directory := area.NewDirectory(filepath.Join(t.TempDir(), "private"), func() error { t.Error("attempted persistence"); return graph.ErrRevoked })
	f, err := directory.Capture(t.Context(), r, r.Scope)
	testutil.FailErr(t, "capture inventory", err)
	broker, err := f.StoredBroker("/db", false, func(ctx context.Context, key, id string) (relation.Source, io.Closer, error) {
		src := graph.NewSourceWithBudget(cache, leased{w, key, 1}, p, analysis)
		return src, src, nil
	})
	testutil.FailErr(t, "workspace broker", err)
	var out bytes.Buffer
	res, runErr := shell.Run(ctx, shell.Invocation{Args: []string{"/db/sample.db", sql}, Stdout: &out, Stderr: io.Discard, Broker: broker, Budget: budget, OperationID: "1"})
	for _, entry := range f.Entries() {
		cache.Revoke(entry.Key)
	}
	testutil.FailErr(t, "release directory", directory.Close())
	run := limitRun{status: res.Status, incomplete: res.IncompleteEvidence, kind: shell.Kind(runErr), peak: budget.peak, parses: int64(parses.Load()), held: budget.held, retired: retained.held, graphPeak: analysis.peak.Load()}
	for line := range strings.Lines(out.String()) {
		run.rows = append(run.rows, strings.TrimSpace(line))
	}
	return run
}

// A charged limit can narrow evidence or stop with a typed cause; it never
// ends a read untyped, claims completeness or invents a row.
func TestGraphLimitsAcrossGrammars(t *testing.T) {
	const copies = 40
	const sql = "SELECT caller_id,callee_id,path,line,col FROM calls ORDER BY 1,2,3,4,5;"
	seen := map[string]int{}
	for _, s := range grammar.Samples {
		t.Run(s.Lang, func(t *testing.T) {
			w := workspace{}
			for i := range copies {
				w[fmt.Sprintf("%s/m%02d/%s", s.Lang, i, s.Path)] = s.Text
			}
			full := runWithin(t, w, 1<<40, sql)
			if full.kind != "" || (full.status != 0 && full.status != 3) || full.status == 3 != full.incomplete {
				t.Fatalf("unbounded baseline %+v", full)
			}
			step := max(full.graphPeak/16, 1)
			limits := []int64{1024}
			for i := range int64(33) {
				limits = append(limits, full.peak-i*step)
			}
			for _, limit := range limits {
				run := runWithin(t, w, limit, sql)
				mode := ""
				switch {
				case run.kind == shell.BudgetExceeded && run.status != 0 && subset(run.rows, full.rows):
					// Output delivery shares the account, so a stop may follow rows.
					mode = "typed stop"
				case run.kind != "":
					t.Fatalf("limit %d ended %s: %+v", limit, run.kind, run)
				case run.status == 0 && (full.status != 0 || !slices.Equal(run.rows, full.rows)):
					t.Fatalf("limit %d claimed completeness: %+v versus %+v", limit, run, full)
				case run.status != 0 && (run.status != 3 || !run.incomplete):
					t.Fatalf("limit %d partial without evidence status: %+v", limit, run)
				case slices.Equal(run.rows, full.rows) && limit == full.peak:
					mode = "unconstrained"
				case slices.Equal(run.rows, full.rows):
					mode = "complete rows below peak"
				case len(run.rows) == 0:
					mode = "omitted inputs"
				case !subset(run.rows, full.rows):
					t.Fatalf("limit %d invented rows: %+v versus %+v", limit, run, full)
				default:
					mode = "narrowed rows"
				}
				if run.peak > limit || run.held != 0 || run.retired != 0 || run.parses > full.parses {
					t.Fatalf("limit %d unbounded or leaked: %+v", limit, run)
				}
				seen[mode]++
				if limit == full.peak && (run.status != full.status || !slices.Equal(run.rows, full.rows)) {
					t.Fatalf("exact limit changed the answer: %+v versus %+v", run, full)
				}
			}
		})
	}
	t.Logf("outcomes across limits: %v", seen)
	for _, mode := range []string{"complete rows below peak", "omitted inputs", "typed stop"} {
		if seen[mode] == 0 {
			t.Errorf("no limit produced %s: %v", mode, seen)
		}
	}
}

func subset(rows, of []string) bool {
	counts := make(map[string]int, len(of))
	for _, row := range of {
		counts[row]++
	}
	for _, row := range rows {
		if counts[row] == 0 {
			return false
		}
		counts[row]--
	}
	return true
}
