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
	"testing"
	"time"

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
	status     int
	incomplete bool
	kind       shell.ErrorKind
	rows       []string
	peak       int64
	analysis   map[int64]int
}

const mark = "SELECT 'statement';"

// run answers the statements in one invocation and returns the last one.
func (s *session) run(limit int64, statements ...string) statement {
	s.t.Helper()
	s.budget = &capped{limit: limit}
	s.sizes = &sizes{account: s.budget, live: map[int64]int{}, seen: map[int64]int{}}
	var out bytes.Buffer
	// Drive the statement deadline from a manual clock so memory-budget
	// narrowing does not race wall-clock parse speed under -race.
	manualDeadline := func(time.Duration) (<-chan time.Time, func()) {
		return make(chan time.Time), func() {}
	}
	res, err := shell.Run(s.t.Context(), shell.Invocation{Args: []string{"/db/sample.db", strings.Join(statements, mark)}, Stdout: &out, Stderr: io.Discard, Broker: s.broker, Budget: s.budget, OperationID: "1", DeadlineAfter: manualDeadline})
	if s.budget.held != 0 {
		s.t.Fatalf("invocation left %d bytes charged", s.budget.held)
	}
	answer := statement{status: res.Status, incomplete: res.IncompleteEvidence, kind: shell.Kind(err), peak: s.budget.peak, analysis: s.sizes.seen}
	text := out.String()
	if i := strings.LastIndex(text, "statement\n"); i >= 0 {
		text = text[i+len("statement\n"):]
	}
	for line := range strings.Lines(text) {
		answer.rows = append(answer.rows, strings.TrimSpace(line))
	}
	return answer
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
// in earlier ones that left syntax cached.
func TestCallsIndependentOfEarlierStatements(t *testing.T) {
	const files = 24
	before := [][]string{
		nil,
		{"SELECT count(*) FROM definitions;"},
		{"SELECT count(*) FROM diagnostics;"},
		{"SELECT count(*) FROM definitions;", "SELECT count(*) FROM unresolved_calls;"},
	}
	var partials int
	for _, s := range grammar.Samples {
		t.Run(s.Lang, func(t *testing.T) {
			w := project(s.Lang, s.Path, s.Text, files, 1)
			probe := openSession(t, w)
			full := probe.run(1<<40, callRows)
			probe.close()
			if full.kind != "" || len(full.rows) == 0 {
				return // this grammar's sample publishes no call rows
			}
			cost := fileCost(t, full.analysis, files)
			for _, keep := range []int64{files, files / 2, 1, 0} {
				limit := full.peak - (files-keep)*cost
				var want *statement
				for _, earlier := range before {
					// Fresh: a new cache answers the earlier statements and
					// the last one in a single invocation.
					fresh := openSession(t, w)
					together := fresh.run(limit, append(slices.Clone(earlier), callRows)...)
					fresh.close()
					// Warm: earlier invocations leave syntax cached first.
					warm := openSession(t, w)
					stopped := false
					for _, sql := range earlier {
						stopped = stopped || warm.run(limit, sql).kind != ""
					}
					alone := warm.run(limit, callRows)
					warm.close()
					if want == nil {
						want = &alone
					}
					// Status covers the whole invocation, so it is compared
					// only where the statement ran alone.
					if !slices.Equal(alone.rows, want.rows) || alone.kind != want.kind || alone.status != want.status {
						t.Fatalf("keep %d after earlier invocations %q: rows %d status %d %s, first answer rows %d status %d %s", keep, earlier, len(alone.rows), alone.status, alone.kind, len(want.rows), want.status, want.kind)
					}
					// An earlier statement that stops by itself ends the
					// invocation before the last statement runs.
					if !stopped && (!slices.Equal(together.rows, want.rows) || together.kind != want.kind) {
						t.Fatalf("keep %d after %q in one invocation: rows %d %s, alone rows %d %s", keep, earlier, len(together.rows), together.kind, len(want.rows), want.kind)
					}
				}
				if want.status == 3 && len(want.rows) > 0 {
					partials++
				}
			}
		})
	}
	if partials == 0 {
		t.Error("no limit produced a partial answer with rows")
	}
}

// Projects with as many files as a mid-sized repository answer calls
// completely at their measured need. Below it, the files that still fit keep
// their rows, whole and in deterministic order, instead of every input being
// omitted. The statement delivers one line, so output never competes with
// the files for room; listing the same rows must then fit too.
func TestCallsKeepFilesThatFit(t *testing.T) {
	const files = 332
	const tally = "SELECT count(*), count(DISTINCT path) FROM calls;"
	var narrowed int
	for _, s := range grammar.Samples {
		t.Run(s.Lang, func(t *testing.T) {
			w := project(s.Lang, s.Path, s.Text, files, 1)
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
			for _, keep := range []int64{files - 1, files / 2, files / 8} {
				limit := full.peak - (files-keep)*cost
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
				}
				// Delivering those rows needs no more room than counting them.
				session = openSession(t, w)
				listed := session.run(limit, callRows)
				session.close()
				if listed.kind != "" || len(listed.rows) != n || listed.status != got.status || !subset(listed.rows, all.rows) {
					t.Fatalf("keep %d listed %d rows (%s, status %d) after counting %d", keep, len(listed.rows), listed.kind, listed.status, n)
				}
				last = kept
				narrowed++
			}
		})
	}
	if narrowed == 0 {
		t.Error("no grammar narrowed calls to the files that fit")
	}
}
