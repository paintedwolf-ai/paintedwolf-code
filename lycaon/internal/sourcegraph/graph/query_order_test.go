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

	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

// linesParser declares a function that other files see for each line that starts
// with def.
type linesParser struct{ countedParser }

func (p *linesParser) Parse(ctx context.Context, f File, b []byte) (Syntax, error) {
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

type tightBudget struct {
	mu          sync.Mutex
	limit, held int64
}

func (b *tightBudget) Reserve(_ context.Context, _ string, n int64) (func(), error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.held+n > b.limit {
		return nil, ErrLimit
	}
	b.held += n
	return func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		b.held -= n
	}, nil
}

// historyLease lists by path and prefix and has an earlier revision.
type historyLease struct {
	*cappedPrefixLease
	base *lease
}

func (l *historyLease) Base(context.Context) (View, error) { return l.base, nil }

// Whatever a source keeps from earlier queries, and whichever they were, the
// next query answers as it would have alone, with room for any number of files.
func TestAnswersIgnoreEarlierQueries(t *testing.T) {
	t.Parallel()
	const count = 34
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
	queries := map[string]query{
		"files": whole("files"), "refs": whole("refs"), "nodes": whole("nodes"), "changes": whole("changes"),
		"calls": whole("calls"), "definitions": whole("definitions"), "calls and definitions": whole("calls", "definitions"),
		"path": at("m00.py"), "other path": at("m01.py"),
		"refs under": under("m0", "refs"), "refs under other": under("m1", "refs"), "definitions under": under("m0", "definitions"),
	}
	ask := func(t *testing.T, limit int64, q query, earlier ...query) (answer string, left int) {
		account := &tightBudget{limit: limit}
		cache := NewCacheWithBudget(nil)
		defer cache.Close()
		view := &historyLease{&cappedPrefixLease{cappedPathLease: &cappedPathLease{lease: now}}, before}
		src := NewSourceWithBudget(cache, view, &linesParser{}, account)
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
