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
	"testing/synctest"

	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/howl/shell"
	area "github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/sourceparse/testdata/grammar"
	"github.com/lycaon/lycaon/internal/testutil"
)

const callRows = "SELECT caller_id,callee_id,path,line,col FROM calls ORDER BY 1,2,3,4,5;"

// session keeps one syntax cache across invocations, as the host does, and
// gives each invocation its own working account.
type session struct {
	t      *testing.T
	cache  *graph.Cache
	parser *Parser
	broker shell.Broker
	budget *capped
	sizes  *sizes
	close  func()
}

// sizes records, for each reservation size, the most reservations of that
// size held at once: a file's analysis is held for the whole statement,
// its parse scratch only while it parses.
type sizes struct {
	account    relation.Budget
	mu         sync.Mutex
	live, seen map[int64]int
}

func (s *sizes) Reserve(ctx context.Context, root string, n int64) (func(), error) {
	release, err := s.account.Reserve(ctx, root, n)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.live[n]++
	s.seen[n] = max(s.seen[n], s.live[n])
	return func() {
		s.mu.Lock()
		s.live[n]--
		s.mu.Unlock()
		release()
	}, nil
}

func openSession(t *testing.T, w workspace) *session {
	t.Helper()
	s := &session{t: t, cache: graph.NewCacheWithBudget(&capped{limit: 1 << 40}), parser: New()}
	r := inventory{area.Inventory{Scope: area.Scope{Project: "app", Session: "session", Actor: "owner"}, Roots: []area.Root{{ID: "fixture", Label: "sample", Visible: true, Authority: "visible"}}}}
	directory := area.NewDirectory(filepath.Join(t.TempDir(), "private"), func() error { t.Error("attempted persistence"); return graph.ErrRevoked })
	f, err := directory.Capture(t.Context(), r, r.Scope)
	testutil.FailErr(t, "capture inventory", err)
	s.broker, err = f.StoredBroker("/db", false, func(ctx context.Context, key, id string) (relation.Source, io.Closer, error) {
		src := graph.NewSourceWithBudget(s.cache, leased{w, key, 1}, s.parser, s.sizes)
		return src, src, nil
	})
	testutil.FailErr(t, "workspace broker", err)
	s.close = func() {
		for _, entry := range f.Entries() {
			s.cache.Revoke(entry.Key)
		}
		testutil.FailErr(t, "release directory", directory.Close())
	}
	return s
}

// statement is the answer to the last statement of one invocation.
type statement struct {
	status          int
	incomplete      bool
	kind            shell.ErrorKind
	rows            []string
	perStatement    [][]string
	peak            int64
	analysis        map[int64]int
	stderr          string
	limitedFiles    int64
	limitedUnscoped bool
	narrows         bool
	statements      []shell.StatementResult
}

const mark = "SELECT 'statement';"

// run answers the statements in one invocation and returns the last one.
func (s *session) run(limit int64, statements ...string) statement {
	s.t.Helper()
	s.budget = &capped{limit: limit}
	s.sizes = &sizes{account: s.budget, live: map[int64]int{}, seen: map[int64]int{}}
	var out, diagnostics bytes.Buffer
	res, err := shell.Run(s.t.Context(), shell.Invocation{Args: []string{"/db/sample.db", strings.Join(statements, mark)}, Stdout: &out, Stderr: &diagnostics, Broker: s.broker, Budget: s.budget, OperationID: "1"})
	if s.budget.held != 0 {
		s.t.Fatalf("invocation left %d bytes charged", s.budget.held)
	}
	answer := statement{
		status:          res.Status,
		incomplete:      res.IncompleteEvidence,
		kind:            shell.Kind(err),
		peak:            s.budget.peak,
		analysis:        s.sizes.seen,
		stderr:          diagnostics.String(),
		limitedFiles:    res.LimitedFiles,
		limitedUnscoped: res.LimitedUnscoped,
		narrows:         res.PrefixNarrows(),
		statements:      res.Statements,
	}
	parts := strings.Split(out.String(), "statement\n")
	answer.perStatement = make([][]string, len(parts))
	for i, part := range parts {
		for line := range strings.Lines(part) {
			answer.perStatement[i] = append(answer.perStatement[i], strings.TrimSpace(line))
		}
	}
	if len(answer.perStatement) > 0 {
		answer.rows = answer.perStatement[len(answer.perStatement)-1]
	}
	return answer
}

// offClock runs check on a clock that stands still while it works, so only
// the memory account can stop a statement, never its wall deadline.
func offClock(check func(*testing.T)) func(*testing.T) {
	return func(t *testing.T) { synctest.Test(t, check) }
}

// eachGrammar runs check off the clock for every sample, side by side: each
// has a cache, a parser and an account of its own.
func eachGrammar(t *testing.T, check func(t *testing.T, lang, path, text string)) {
	t.Helper()
	for _, s := range grammar.Samples {
		t.Run(s.Lang, func(t *testing.T) {
			t.Parallel()
			offClock(func(t *testing.T) { check(t, s.Lang, s.Path, s.Text) })(t)
		})
	}
}

func project(lang, path, text string, files, repeat int) workspace {
	w := workspace{}
	body := strings.Repeat(text+"\n", repeat)
	for i := range files {
		w[fmt.Sprintf("%s/m%03d/%s", lang, i, path)] = body
	}
	return w
}

// fileCost is the analysis every copy of one file holds at once.
func fileCost(t *testing.T, seen map[int64]int, files int) int64 {
	t.Helper()
	var cost int64
	for n, count := range seen {
		if count == files {
			if cost != 0 {
				t.Fatalf("two reservation sizes held %d at once: %v", files, seen)
			}
			cost = n
		}
	}
	if cost == 0 {
		t.Fatalf("no reservation held once per file: %v", seen)
	}
	return cost
}

// The same statement over the same snapshot and account gives the same rows
// and status whatever the session asked before, in the same invocation or
// in earlier ones that left syntax cached. This holds for every relation a
// path prefix can scope, over the whole tree and under a prefix.
func TestRelationsIndependentOfEarlierStatements(t *testing.T) {
	t.Parallel()
	// An omitted file still publishes its omission, so partial answers with
	// rows need this many files.
	const files, inside = 24, 12
	tables := prefixTables(t)
	scopes := []string{"", " WHERE path LIKE 'in/%'"}
	var partials atomic.Int64
	t.Cleanup(func() {
		if partials.Load() == 0 {
			t.Error("no limit produced a partial answer with rows")
		}
	})
	eachGrammar(t, func(t *testing.T, lang, path, text string) {
		w := workspace{}
		for i := range files {
			dir := "out"
			if i < inside {
				dir = "In"
			}
			w[fmt.Sprintf("%s/m%02d/%s", dir, i, path)] = text
		}
		for _, table := range tables {
			for _, where := range scopes {
				query := "SELECT * FROM " + table + where + ";"
				// Every other relation, in both scopes, asked first.
				var others []string
				for _, other := range tables {
					for _, scope := range scopes {
						if other != table || scope != where {
							others = append(others, "SELECT count(*) FROM "+other+scope+";")
						}
					}
				}
				probe := openSession(t, w)
				full := probe.run(1<<40, query)
				probe.close()
				if full.kind != "" {
					t.Fatalf("%s failed unbounded probe: %+v", query, full)
				}
				if len(full.rows) == 0 {
					continue // this sample publishes no rows here
				}
				analyzed := files
				if where != "" {
					analyzed = inside
				}
				cost := fileCost(t, full.analysis, analyzed)
				for _, keep := range []int64{int64(analyzed) - 1, int64(analyzed) / 2} {
					limit := full.peak - (int64(analyzed)-keep)*cost
					fresh := openSession(t, w)
					want := fresh.run(limit, query)
					fresh.close()
					slices.Sort(want.rows)

					warm := openSession(t, w)
					together := warm.run(limit, append(slices.Clone(others), query)...)
					stopped := false
					if together.kind != "" {
						// The statements after a stop left nothing cached yet.
						for _, sql := range others {
							stopped = stopped || warm.run(limit, sql).kind != ""
						}
					}
					alone := warm.run(limit, query)
					warm.close()
					slices.Sort(together.rows)
					slices.Sort(alone.rows)
					// Status covers the whole invocation, so it is
					// compared only where the statement ran alone.
					if !slices.Equal(alone.rows, want.rows) || alone.kind != want.kind || alone.status != want.status {
						t.Fatalf("%s keep %d after %d earlier statements: rows %d status %d %s, first answer rows %d status %d %s", query, keep, len(others), len(alone.rows), alone.status, alone.kind, len(want.rows), want.status, want.kind)
					}
					// An earlier statement that stops by itself ends
					// the invocation before the last one runs.
					if !stopped && (!slices.Equal(together.rows, want.rows) || together.kind != want.kind) {
						t.Fatalf("%s keep %d after %d statements in one invocation: rows %d %s, alone rows %d %s", query, keep, len(others), len(together.rows), together.kind, len(want.rows), want.kind)
					}
					if want.status == 3 && len(want.rows) > 0 {
						partials.Add(1)
					}
				}
			}
		}
	})
}

// prefixTables lists the graph relations a path prefix can scope.
func prefixTables(t *testing.T) []string {
	t.Helper()
	objects, err := schema.Objects()
	testutil.FailErr(t, "list schema objects", err)
	var tables []string
	for _, o := range objects {
		if o.Kind == schema.Graph && relation.PrefixLocal(o.Name) {
			tables = append(tables, o.Name)
		}
	}
	return tables
}

// Projects with more files than a call lists candidates answer calls
// completely at their measured need. Below it, the files that still fit keep
// their rows, whole and in deterministic order, instead of every input being
// omitted. The statement delivers one line, so output never competes with
// the files for room; listing the same rows must then fit too.
func TestCallsKeepFilesThatFit(t *testing.T) {
	t.Parallel()
	const tally = "SELECT count(*), count(DISTINCT path) FROM calls;"
	// call_candidates has no path of its own, so no path prefix narrows it.
	const candidates = "SELECT count(*) FROM call_candidates;"
	var narrowed, unscoped atomic.Int64
	t.Cleanup(func() {
		if narrowed.Load() == 0 {
			t.Error("no grammar narrowed calls to the files that fit")
		}
		if unscoped.Load() == 0 {
			t.Error("no grammar left files out of call_candidates")
		}
	})
	eachGrammar(t, func(t *testing.T, lang, path, text string) {
		// Below room for about 25 files, the statement's own need and the
		// omissions leave none.
		files, fewest := graph.MaxCandidates+16, 30
		if lang == "scheme" || lang == "lua" {
			// As many files as a mid-sized repository, in the grammars with
			// calls that parse them fastest.
			files, fewest = 332, 41
		}
		w := project(lang, path, text, files, 1)
		probe := openSession(t, w)
		full := probe.run(1<<40, tally)
		var rows, paths int
		if full.kind != "" || len(full.rows) != 1 {
			t.Fatalf("unbounded tally %+v", full)
		}
		fmt.Sscanf(full.rows[0], "%d|%d", &rows, &paths)
		if rows == 0 {
			probe.close()
			return // this grammar's sample publishes no call rows
		}
		per := rows / files
		if paths != files || per*files != rows {
			t.Fatalf("copies publish unequal rows: %d over %d of %d files", rows, paths, files)
		}
		if strings.Contains(full.stderr, "resource_limit_files=") {
			t.Fatalf("complete analysis reports files left out: %q", full.stderr)
		}
		cost := fileCost(t, full.analysis, files)
		all := probe.run(1<<40, callRows)
		at := probe.run(full.peak, tally)
		probe.close()
		if at.status != full.status || !slices.Equal(at.rows, full.rows) {
			t.Fatalf("measured need %d changed the answer: %+v versus %+v", full.peak, at, full)
		}
		last := files
		// Each omitted file still publishes omission rows, so room for
		// a few files is not room for one beside every omission.
		for _, keep := range []int64{int64(files) - 1, int64(files) / 2, int64(fewest)} {
			limit := full.peak - (int64(files)-keep)*cost
			session := openSession(t, w)
			got := session.run(limit, tally)
			session.close()
			var n, kept int
			if len(got.rows) == 1 {
				fmt.Sscanf(got.rows[0], "%d|%d", &n, &kept)
			}
			switch {
			case got.kind != "" || len(got.rows) != 1:
				t.Fatalf("keep %d (limit %d) ended %s with %d lines", keep, limit, got.kind, len(got.rows))
			case got.status != 3 || !got.incomplete || kept == files:
				t.Fatalf("keep %d claimed completeness: status %d, %d of %d files", keep, got.status, kept, files)
			case kept == 0:
				t.Fatalf("keep %d: room for %d files kept none", keep, keep)
			case n != kept*per:
				t.Fatalf("keep %d kept part of a file: %d rows over %d files, %d per file", keep, n, kept, per)
			case kept > last:
				t.Fatalf("keep %d kept more files (%d) than a larger account (%d)", keep, kept, last)
			case !strings.Contains(got.stderr, fmt.Sprintf(" resource_limit_files=%d\n", files-kept)):
				t.Fatalf("keep %d left out %d files but reported %q", keep, files-kept, got.stderr)
			case !got.narrows:
				t.Fatalf("keep %d: a path prefix narrows calls, but the result says it does not", keep)
			}
			session = openSession(t, w)
			cross := session.run(limit, candidates)
			session.close()
			if strings.Contains(cross.stderr, " resource_limit_files=") {
				unscoped.Add(1)
				if cross.narrows {
					t.Fatalf("keep %d: no path prefix narrows call_candidates, but the result says one does", keep)
				}
			}
			// Delivering those rows needs no more room than counting them.
			session = openSession(t, w)
			listed := session.run(limit, callRows)
			session.close()
			if listed.kind != "" || len(listed.rows) != n || listed.status != got.status || !subset(listed.rows, all.rows) {
				t.Fatalf("keep %d listed %d rows (%s, status %d) after counting %d", keep, len(listed.rows), listed.kind, listed.status, n)
			}
			last = kept
			narrowed.Add(1)
		}
	})
}

// A Python callee lookup over more source than any fixed summary total is
// bounded by the invocation account alone. Each file's parse reservation
// fills most of the summary stream's scratch window, so files are summarized
// one at a time and the account's peak does not depend on scheduling. At
// that measured need and above, the answer is complete; one byte below it a
// file is left out at the resource limit or the statement stops, and the
// account is never exceeded.
func TestPythonSummariesAnswerAtTheirMeasuredNeed(t *testing.T) {
	offClock(checkPythonSummaries)(t)
}

func checkPythonSummaries(t *testing.T) {
	const files = 33
	data := strings.Repeat("x", 800<<10)
	w := workspace{"lib.py": "def f():\n    return 1\n"}
	for i := range files {
		w[fmt.Sprintf("m%02d.py", i)] = "from lib import f\ndef g():\n    return f()\nDATA = \"" + data + "\"\n"
	}
	const tally = "SELECT count(*), count(DISTINCT path) FROM calls WHERE callee='lib.f';"
	want := []string{fmt.Sprintf("%d|%d", files, files)}
	probe := openSession(t, w)
	need := probe.run(1<<40, tally)
	probe.close()
	if need.kind != "" || need.status != 0 || !slices.Equal(need.rows, want) {
		t.Fatalf("unbounded account answered %+v", need)
	}
	for _, limit := range []int64{need.peak - 1, need.peak, need.peak + 1} {
		s := openSession(t, w)
		got := s.run(limit, tally)
		s.close()
		switch {
		case got.peak > limit:
			t.Fatalf("limit %d: account held %d", limit, got.peak)
		case limit >= need.peak:
			if got.kind != "" || got.status != 0 || !slices.Equal(got.rows, want) {
				t.Fatalf("limit %d at or above the measured need %d: %+v", limit, need.peak, got)
			}
		case got.kind == shell.BudgetExceeded:
		case got.kind != "" || got.status != 3 || !got.incomplete || !strings.Contains(got.stderr, " resource_limit_files="):
			t.Fatalf("limit %d below the measured need %d: %+v", limit, need.peak, got)
		}
	}
}

// Mixed sequences combining prefix-local and unscoped limited reads followed by
// a successful read preserve every statement's rows, status, and coverage
// against standalone runs, and attribute resource-limit counts and prefix
// narrowing across the whole sequence without letting the later success clear
// or reassign them.
func TestMixedLimitedSequencePreservesPerStatementEffectsAndAttribution(t *testing.T) {
	const files, inside = 24, 12
	var body strings.Builder
	body.WriteString("package m\n")
	for j := range 12 {
		fmt.Fprintf(&body, "func helper%02d(x int) int { return x }\nfunc caller%02d(y int) int { return helper%02d(y) }\n", j, j, j)
	}
	src := body.String()
	w := workspace{}
	for i := range files {
		dir := "out"
		if i < inside {
			dir = "in"
		}
		w[fmt.Sprintf("%s/m%02d/pkg.go", dir, i)] = src
	}
	const (
		scopedSQL   = "SELECT caller_id,callee_id,path,line,col FROM calls ORDER BY 1,2,3,4,5;"
		unscopedSQL = "SELECT id,function_id,position,name FROM parameters ORDER BY 1,2,3,4;"
		successSQL  = "SELECT id,name,path FROM definitions WHERE path LIKE 'in/m00/%' ORDER BY 1,2,3;"
		coverageSQL = "SELECT path,relation,complete,examined,omitted FROM coverage WHERE path LIKE 'in/m00/%' ORDER BY 1,2;"
	)
	probe := openSession(t, w)
	fullScoped := probe.run(1<<40, scopedSQL)
	fullUnscoped := probe.run(1<<40, unscopedSQL)
	probe.close()
	cost := fileCost(t, fullUnscoped.analysis, files)
	limit := min(fullScoped.peak, fullUnscoped.peak) - 4*cost

	standalone := map[string]statement{}
	for _, sql := range []string{scopedSQL, unscopedSQL, successSQL, coverageSQL} {
		s := openSession(t, w)
		standalone[sql] = s.run(limit, sql)
		s.close()
	}
	if standalone[scopedSQL].status != 3 || standalone[scopedSQL].limitedFiles == 0 || standalone[scopedSQL].limitedUnscoped || !standalone[scopedSQL].narrows || len(standalone[scopedSQL].rows) == 0 {
		t.Fatalf("standalone scoped = %+v", standalone[scopedSQL])
	}
	if standalone[unscopedSQL].status != 3 || standalone[unscopedSQL].limitedFiles == 0 || !standalone[unscopedSQL].limitedUnscoped || standalone[unscopedSQL].narrows || len(standalone[unscopedSQL].rows) == 0 {
		t.Fatalf("standalone unscoped = %+v", standalone[unscopedSQL])
	}
	if standalone[scopedSQL].limitedFiles == standalone[unscopedSQL].limitedFiles {
		t.Fatalf("scoped and unscoped standalone omitted counts collided (%d); need distinct counts to catch swapped attribution", standalone[scopedSQL].limitedFiles)
	}
	for _, okSQL := range []string{successSQL, coverageSQL} {
		if standalone[okSQL].status != 0 || standalone[okSQL].incomplete || standalone[okSQL].limitedFiles != 0 || len(standalone[okSQL].rows) == 0 {
			t.Fatalf("standalone %s = %+v", okSQL, standalone[okSQL])
		}
	}

	sequences := []struct {
		name       string
		stmts      []string
		wantPrefix bool
	}{
		{name: "scoped-unscoped-success", stmts: []string{scopedSQL, unscopedSQL, successSQL, coverageSQL}, wantPrefix: false},
		{name: "unscoped-scoped-success", stmts: []string{unscopedSQL, scopedSQL, successSQL, coverageSQL}, wantPrefix: false},
		{name: "scoped-success", stmts: []string{scopedSQL, successSQL, coverageSQL}, wantPrefix: true},
		{name: "unscoped-success", stmts: []string{unscopedSQL, successSQL, coverageSQL}, wantPrefix: false},
	}
	for _, seq := range sequences {
		t.Run(seq.name, func(t *testing.T) {
			var wantLimited int64
			wantUnscoped := false
			for _, sql := range seq.stmts {
				wantLimited += standalone[sql].limitedFiles
				wantUnscoped = wantUnscoped || standalone[sql].limitedUnscoped
			}

			// Single invocation: check every statement's rows and typed
			// per-statement identity, status, and omission attribution before
			// formatting, plus whole-invocation aggregate attribution.
			one := openSession(t, w)
			got := one.run(limit, seq.stmts...)
			one.close()
			if len(got.perStatement) != len(seq.stmts) {
				t.Fatalf("got %d statement outputs, want %d", len(got.perStatement), len(seq.stmts))
			}
			wantStmtCount := 2*len(seq.stmts) - 1
			if len(got.statements) != wantStmtCount {
				t.Fatalf("got %d typed statement results, want %d", len(got.statements), wantStmtCount)
			}
			for i, sql := range seq.stmts {
				want := standalone[sql]
				if !slices.Equal(got.perStatement[i], want.rows) {
					t.Fatalf("statement %d (%s) rows = %d, standalone %d", i+1, sql, len(got.perStatement[i]), len(want.rows))
				}
				stmt := got.statements[2*i]
				wantIndex := 2*i + 1
				if stmt.Index != wantIndex || stmt.Status != want.status || stmt.IncompleteEvidence != want.incomplete ||
					stmt.LimitedFiles != want.limitedFiles || stmt.LimitedUnscoped != want.limitedUnscoped {
					t.Fatalf("statement %d (%s) typed = %+v, want (Index=%d Status=%d Incomplete=%v LimitedFiles=%d LimitedUnscoped=%v)",
						wantIndex, sql, stmt, wantIndex, want.status, want.incomplete, want.limitedFiles, want.limitedUnscoped)
				}
			}
			if got.status != 3 || !got.incomplete || got.limitedFiles != wantLimited || got.limitedUnscoped != wantUnscoped || got.narrows != seq.wantPrefix {
				t.Fatalf("single invocation = (status=%d incomplete=%v limited=%d unscoped=%v narrows=%v), want (3, true, %d, %v, %v)",
					got.status, got.incomplete, got.limitedFiles, got.limitedUnscoped, got.narrows, wantLimited, wantUnscoped, seq.wantPrefix)
			}

			// Separate invocations on a warm cache: every statement's rows,
			// status, coverage, and attribution match standalone runs.
			warm := openSession(t, w)
			defer warm.close()
			for i, sql := range seq.stmts {
				step := warm.run(limit, sql)
				want := standalone[sql]
				if !slices.Equal(step.rows, want.rows) || step.status != want.status || step.incomplete != want.incomplete ||
					step.limitedFiles != want.limitedFiles || step.limitedUnscoped != want.limitedUnscoped || step.narrows != want.narrows {
					t.Fatalf("warm step %d (%s) = (rows=%d status=%d incomplete=%v limited=%d unscoped=%v narrows=%v), standalone = (rows=%d status=%d incomplete=%v limited=%d unscoped=%v narrows=%v)",
						i+1, sql, len(step.rows), step.status, step.incomplete, step.limitedFiles, step.limitedUnscoped, step.narrows,
						len(want.rows), want.status, want.incomplete, want.limitedFiles, want.limitedUnscoped, want.narrows)
				}
			}
		})
	}
}
