package graph

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

// finishOrderParser lets a test choose which of the files parsed together
// finishes first. A line starting with def declares a function other files see.
type finishOrderParser struct {
	countedParser
	delay func(File) time.Duration
}

func (p *finishOrderParser) Parse(ctx context.Context, f File, b []byte) (Syntax, error) {
	time.Sleep(p.delay(f))
	s, err := p.countedParser.Parse(ctx, f, b)
	line, start := 0, 0
	for text := range strings.Lines(string(b)) {
		line++
		if name, _, ok := strings.Cut(strings.TrimPrefix(text, "def "), "("); ok {
			s.Nodes = append(s.Nodes,
				Node{Kind: "function_definition", Line: line, Column: 1, Start: start, End: start + len(text), Parent: 0},
				Node{Kind: "identifier", Field: "name", Line: line, Column: 5, Start: start + 4, End: start + 4 + len(name), Parent: len(s.Nodes)})
		}
		start += len(text)
	}
	return s, err
}

// startOrderView lets a test choose when each file's read may begin.
type startOrderView struct {
	*lease
	begin time.Time
	start func(File) time.Duration
}

func (v *startOrderView) ValidateCapture(ctx context.Context, f File) error {
	time.Sleep(time.Until(v.begin.Add(v.start(f))))
	return v.Validate(ctx)
}

type tightBudget struct {
	mu                sync.Mutex
	limit, held, peak int64
}

func (b *tightBudget) Reserve(_ context.Context, _ string, n int64) (func(), error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.held+n > b.limit {
		return nil, ErrLimit
	}
	b.held += n
	b.peak = max(b.peak, b.held)
	return func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		b.held -= n
	}, nil
}

// Files are summarized several at a time. Which of them fit a tight budget
// depends on the inventory and the budget, never on which were read together,
// which finished first or which an earlier statement had already read.
func TestSummaryAdmissionIgnoresFinishOrder(t *testing.T) {
	const count = 40
	exports := ""
	for i := range 8 {
		exports += fmt.Sprintf("def exported_%d(): pass\n", i)
	}
	index := map[string]int{}
	inventory := func(size func(i int) int) map[string]string {
		files := map[string]string{}
		for i := range count {
			name := fmt.Sprintf("m%02d.py", i)
			files[name], index[name] = exports+strings.Repeat("x", size(i)), i
		}
		return files
	}
	type order struct {
		start, parse func(File) time.Duration
		warm         bool
	}
	now := func(File) time.Duration { return 0 }
	alone := order{parse: now, start: func(f File) time.Duration { return time.Duration(index[f.Path]) * time.Second }}
	orders := map[string]order{
		"in order":      {start: now, parse: alone.start},
		"later first":   {start: now, parse: func(f File) time.Duration { return time.Duration(count-index[f.Path]) * time.Second }},
		"larger first":  {start: now, parse: func(f File) time.Duration { return time.Hour - time.Duration(f.Size)*time.Millisecond }},
		"smaller first": {start: now, parse: func(f File) time.Duration { return time.Duration(f.Size) * time.Millisecond }},
		"alone, later first": {parse: now, start: func(f File) time.Duration {
			// The first file's read has to begin before others are started.
			if index[f.Path] == 0 {
				return 0
			}
			group, place := index[f.Path]/MaxWorkers, index[f.Path]%MaxWorkers
			return time.Duration((group+1)*MaxWorkers-place) * time.Second
		}},
		"already read": {start: now, parse: now, warm: true},
	}
	calls := func(ctx context.Context, s *Source) (relation.Snapshot, error) {
		return s.LoadCallee(ctx, []string{"calls"}, "lib.f")
	}
	definitions := func(ctx context.Context, s *Source) (relation.Snapshot, error) {
		return s.Load(ctx, []string{"definitions"})
	}
	type scenario struct {
		files  map[string]string
		tight  string
		demand func(context.Context, *Source) (relation.Snapshot, error)
	}
	// A statement's working account and the account of the shared cache are
	// separate, and either can be the tight one.
	load := func(t *testing.T, c scenario, limit int64, o order) (answer []string, peak int64) {
		synctest.Test(t, func(t *testing.T) {
			statement, retained := &tightBudget{limit: 1 << 40}, &tightBudget{limit: 1 << 40}
			b := map[string]*tightBudget{"statement": statement, "cache": retained}[c.tight]
			b.limit = limit
			cache := NewCacheWithBudget(retained)
			parser := &finishOrderParser{delay: o.parse}
			view := &startOrderView{fixture(c.files), time.Now(), o.start}
			if o.warm {
				earlier := NewSourceWithBudget(cache, view, parser, &tightBudget{limit: 1 << 40})
				_, err := c.demand(t.Context(), earlier)
				if err != nil && !errors.Is(err, ErrLimit) {
					t.Fatalf("limit %d: earlier statement: %v", limit, err)
				}
				earlier.Close()
			}
			src := NewSourceWithBudget(cache, view, parser, statement)
			snap, err := c.demand(t.Context(), src)
			if err != nil && !errors.Is(err, ErrLimit) {
				t.Fatalf("limit %d: %v", limit, err)
			}
			answer = []string{fmt.Sprint(err)}
			for _, row := range snap.Tables["diagnostics"] {
				answer = append(answer, fmt.Sprint(row[0], " ", row[4]))
			}
			slices.Sort(answer)
			src.Close()
			cache.Close()
			if statement.held != 0 || retained.held != 0 {
				t.Errorf("limit %d: still holds %d and %d bytes", limit, statement.held, retained.held)
			}
			peak = b.peak
		})
		return answer, peak
	}
	leftOut := func(answer []string) (files int) {
		if slices.Contains(answer, ErrLimit.Error()) {
			return count
		}
		for _, row := range answer {
			if strings.HasPrefix(row, "resource_limit ") {
				files++
			}
		}
		return files
	}
	// boundaries are the limits just under which one more file is left out. A
	// file admitted before the files ahead of it were charged shows only there.
	boundaries := func(t *testing.T, c scenario, peak int64) (limits []int64) {
		for left := 0; left < count; left += MaxWorkers + 1 {
			low, high := int64(0), peak
			for low+1 < high {
				middle := (low + high) / 2
				if answer, _ := load(t, c, middle, alone); leftOut(answer) <= left {
					high = middle
				} else {
					low = middle
				}
			}
			limits = append(limits, high, low)
		}
		return limits
	}
	varied := inventory(func(i int) int { return 1 + (i*7919)%(64<<10) })
	for name, c := range map[string]scenario{
		"statement": {varied, "statement", calls},
		"cache":     {varied, "cache", calls},
		// Reading equal files costs the same each time, so what earlier files
		// left charged decides which of them still fit.
		"equal files": {inventory(func(int) int { return 100 }), "statement", definitions},
	} {
		t.Run(name, func(t *testing.T) {
			_, peak := load(t, c, 1<<40, alone)
			partial := 0
			for _, limit := range boundaries(t, c, peak) {
				want, _ := load(t, c, limit, alone)
				if left := leftOut(want); left > 0 && left < count {
					partial++
				}
				for name, o := range orders {
					if got, _ := load(t, c, limit, o); !slices.Equal(got, want) {
						t.Errorf("limit %d of %d, %s: %v\none at a time: %v", limit, peak, name, got, want)
					}
				}
			}
			if partial == 0 {
				t.Error("no limit left only some files out")
			}
		})
	}
}

// historyLease lists by path and prefix and has an earlier revision.
type historyLease struct {
	*cappedPrefixLease
	base *lease
}

func (l *historyLease) Base(_ context.Context, _ Reads) (View, error) { return l.base, nil }

// Whatever a source keeps from earlier queries, and whichever they were, the
// next query answers as it would have alone, with room for any number of files.
func TestAnswersIgnoreEarlierQueries(t *testing.T) {
	t.Parallel()
	const count = 34 // enough to be answered from file summaries
	now, before := fixture(map[string]string{}), fixture(map[string]string{})
	before.id.SnapshotID = "zero"
	for i := range count {
		name := fmt.Sprintf("m%02d.py", i)
		now.data[name] = strings.Repeat(fmt.Sprintf("def exported_%d(): pass\n", i), 8)
		before.data[name] = now.data[name] + "def removed(): pass\n"
	}
	type query func(context.Context, *Source) (relation.Snapshot, error)
	whole := func(tables ...string) query {
		return func(ctx context.Context, s *Source) (relation.Snapshot, error) { return s.Load(ctx, tables) }
	}
	under := func(prefix, table string) query {
		return func(ctx context.Context, s *Source) (relation.Snapshot, error) {
			return s.LoadPrefix(ctx, []string{table}, prefix)
		}
	}
	at := func(path string) query {
		return func(ctx context.Context, s *Source) (relation.Snapshot, error) {
			return s.LoadPath(ctx, []string{"definitions"}, path)
		}
	}
	callee := func(name string) query {
		return func(ctx context.Context, s *Source) (relation.Snapshot, error) {
			return s.LoadCallee(ctx, []string{"calls"}, name)
		}
	}
	queries := map[string]query{
		"files": whole("files"), "refs": whole("refs"), "nodes": whole("nodes"), "changes": whole("changes"),
		"calls": whole("calls"), "definitions": whole("definitions"), "calls and definitions": whole("calls", "definitions"),
		"callee": callee("lib.f"), "other callee": callee("lib.g"),
		"path": at("m00.py"), "other path": at("m01.py"),
		"refs under": under("m0", "refs"), "refs under other": under("m1", "refs"), "definitions under": under("m0", "definitions"),
	}
	ask := func(t *testing.T, limit int64, q query, earlier ...query) (answer string, left int) {
		account := &tightBudget{limit: limit}
		cache := NewCacheWithBudget(nil)
		defer cache.Close()
		view := &historyLease{&cappedPrefixLease{cappedPathLease: &cappedPathLease{lease: now}}, before}
		src := NewSourceWithBudget(cache, view, &finishOrderParser{delay: func(File) time.Duration { return 0 }}, account)
		var handed []relation.Snapshot
		var read []string
		for _, first := range earlier {
			snap, err := first(t.Context(), src)
			if err != nil && !errors.Is(err, ErrLimit) {
				t.Fatalf("limit %d: earlier query: %v", limit, err)
			}
			handed, read = append(handed, snap), append(read, fmt.Sprint(snap.Tables))
		}
		snap, err := q(t.Context(), src)
		if err != nil && !errors.Is(err, ErrLimit) {
			t.Fatalf("limit %d: %v", limit, err)
		}
		for i, snap := range handed {
			if fmt.Sprint(snap.Tables) != read[i] {
				t.Errorf("limit %d: a later query changed answer %d already handed out", limit, i)
			}
		}
		src.Close()
		if account.held != 0 {
			t.Errorf("limit %d: still holds %d bytes", limit, account.held)
		}
		for _, row := range snap.Tables["diagnostics"] {
			if row[0] == "resource_limit" {
				left++
			}
		}
		if err != nil {
			left = 1 << 20
		}
		return fmt.Sprint(err, snap.ContentDigest, snap.Tables), left
	}
	all := []query{}
	for _, name := range slices.Sorted(maps.Keys(queries)) {
		all = append(all, queries[name])
	}
	for name, q := range queries {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for _, allowed := range []int{0, 4, count / 2, count} {
				low, high := int64(0), int64(1<<30)
				for low+1 < high {
					middle := (low + high) / 2
					if _, left := ask(t, middle, q); left <= allowed {
						high = middle
					} else {
						low = middle
					}
				}
				for _, limit := range []int64{high, low} {
					want, _ := ask(t, limit, q)
					for earlier, first := range queries {
						if got, _ := ask(t, limit, q, first); got != want {
							t.Errorf("limit %d after %s:\n%.600s\nalone:\n%.600s", limit, earlier, got, want)
						}
					}
					if got, _ := ask(t, limit, q, all...); got != want {
						t.Errorf("limit %d after every query:\n%.600s\nalone:\n%.600s", limit, got, want)
					}
				}
			}
		})
	}
}
