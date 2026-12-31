package graphsql

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/internal/evidence"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/testutil"
)

// shedding analyzes inside the same account as the SQL image: each load
// keeps the widest answer whose analysis still fits and holds that charge
// until Trim.
type shedding struct {
	answers                []answer
	limited                relation.Snapshot
	next, second           string
	limit, held, retained  int64
	loads, trims, fallback int
}

type answer struct {
	snapshot relation.Snapshot
	analysis int64
}

func (s *shedding) Load(ctx context.Context, _ []string) (relation.Snapshot, error) {
	s.loads++
	snapshot := s.limited
	for _, a := range s.answers {
		if s.held+a.analysis+relation.Room(ctx) <= s.limit {
			s.held += a.analysis
			s.retained += a.analysis
			snapshot = a.snapshot
			break
		}
	}
	if s.loads > 1 && s.second != "" {
		snapshot.ID = s.second
	}
	return snapshot, nil
}
func (s *shedding) Trim() bool {
	if s.retained == 0 {
		return false
	}
	s.held -= s.retained
	s.retained = 0
	s.trims++
	return true
}
func (s *shedding) LoadLimited(context.Context, []string) (relation.Snapshot, error) {
	s.fallback++
	snapshot := s.limited
	if s.next != "" {
		snapshot.ID = s.next
	}
	return snapshot, nil
}
func (s *shedding) Reserve(_ context.Context, _ string, n int64) (func(), error) {
	if s.held+n > s.limit {
		return nil, graph.ErrLimit
	}
	s.held += n
	return func() { s.held -= n }, nil
}
func (s *shedding) charged() int64 { return s.held - s.retained }
func (s *shedding) loaded() int    { return s.loads }

func shedSnapshots() (full, narrow, limited relation.Snapshot) {
	call := func(line int64, callee string) []any {
		return []any{"a.f", callee, "a.py", line, int64(1), fmt.Sprint("s", line), "o1", "t1", int64(2), "return", "python"}
	}
	full = relation.Snapshot{ID: "1", Tables: map[string][][]any{
		"calls":       {call(1, "b.g"), call(2, "b.h"), call(3, "b.i")},
		"coverage":    {{"a.py", "calls", int64(1), int64(3), int64(0)}},
		"diagnostics": {},
	}}
	narrow = relation.Snapshot{ID: "1", Tables: map[string][][]any{
		"calls":       {call(1, "b.g")},
		"coverage":    {{"a.py", "calls", int64(1), int64(1), int64(0)}},
		"diagnostics": {},
	}}
	limited = relation.Snapshot{ID: "1", Tables: map[string][][]any{
		"calls":       {},
		"coverage":    {{"a.py", "calls", int64(0), int64(0), nil}},
		"diagnostics": {{"resource_limit", "parse", "calls", "python", "a.py", nil, nil, nil, nil, int64(1)}},
	}}
	return full, narrow, limited
}

// At each boundary the image either fits, narrows the analysis to the files
// that fit beside it, omits every input, or stops typed.
func TestShedAtImageLimits(t *testing.T) {
	full, narrow, limited := shedSnapshots()
	probe, _ := setup(t, &shedding{limit: 1 << 40})
	image := func(s relation.Snapshot) int64 {
		n, err := probe.imageCost(t.Context(), s)
		testutil.FailErr(t, "measure image cost", err)
		return n
	}
	wide, slim, none := image(full), image(narrow), image(limited)
	if !(wide > slim && slim > none && none > 0) {
		t.Fatalf("image costs must order full, narrow, limited: %d %d %d", wide, slim, none)
	}
	// Analysis outweighs the image it publishes, as in the graph.
	fullAnalysis, narrowAnalysis := 10*wide, 2*wide
	for _, step := range []struct {
		limit                                  int64
		rows, loads, trims, narrowed, fallback int
		typed                                  bool
	}{
		{fullAnalysis + wide, 3, 1, 0, 0, 0, false},
		{fullAnalysis + wide - 1, 1, 2, 1, 1, 0, false},
		{narrowAnalysis + slim, 1, 1, 0, 0, 0, false},
		{narrowAnalysis + slim - 1, 0, 2, 1, 1, 0, false},
		{narrowAnalysis - 1, 0, 1, 0, 0, 0, false},
		{none - 1, 0, 1, 0, 0, 1, true},
	} {
		s := &shedding{answers: []answer{{full, fullAnalysis}, {narrow, narrowAnalysis}}, limited: limited, limit: step.limit}
		m, c := setup(t, s)
		m.Begin(t.Context())
		_, err := m.Load(t.Context(), "main", []string{"calls"}, evidence.Scope{})
		work := m.Work()
		counts := s.loads == step.loads && s.trims == step.trims && s.fallback == step.fallback && work.Trimmed == int64(step.trims) && work.Narrowed == int64(step.narrowed) && work.Limited == int64(step.fallback)
		if step.typed {
			if !errors.Is(err, graph.ErrLimit) || !counts {
				t.Fatalf("limit %d: err=%v source=%+v work=%+v", step.limit, err, s, work)
			}
			m.End()
			if s.charged() != 0 {
				t.Fatalf("limit %d leaked %d", step.limit, s.charged())
			}
			continue
		}
		var rows int
		if err == nil {
			err = c.QueryRowContext(t.Context(), "SELECT count(*) FROM calls").Scan(&rows)
		}
		if err != nil || rows != step.rows || !counts || s.held > step.limit {
			t.Fatalf("limit %d (images %d/%d/%d): rows=%d err=%v source=%+v work=%+v", step.limit, wide, slim, none, rows, err, s, work)
		}
		m.End()
	}
}

// A generation published between loads is a stale read, never an untyped
// stop and never rows from two generations.
func TestShedAcrossGenerationChange(t *testing.T) {
	full, narrow, limited := shedSnapshots()
	probe, _ := setup(t, &shedding{limit: 1 << 40})
	wide, err := probe.imageCost(t.Context(), full)
	testutil.FailErr(t, "measure full image cost", err)
	none, err := probe.imageCost(t.Context(), limited)
	testutil.FailErr(t, "measure limited image cost", err)
	for _, tc := range []struct {
		name, second, next string
		limit              int64
		changed            bool
	}{
		{name: "narrowed", second: "2", limit: 11*wide - 1, changed: true},
		{name: "narrowed unchanged", limit: 11*wide - 1},
		{name: "omitted", next: "2", limit: none - 1, changed: true},
		{name: "omitted unchanged", limit: none - 1},
	} {
		s := &shedding{answers: []answer{{full, 10 * wide}, {narrow, 2 * wide}}, limited: limited, limit: tc.limit, next: tc.next, second: tc.second}
		m, _ := setup(t, s)
		m.Begin(t.Context())
		_, err := m.Load(t.Context(), "main", []string{"calls"}, evidence.Scope{})
		m.End()
		if errors.Is(err, ErrGeneration) != tc.changed || tc.changed && errors.Is(err, graph.ErrLimit) || err != nil && s.charged() != 0 {
			t.Fatalf("%s: err=%v source=%+v", tc.name, err, s)
		}
	}
}

// neighbour keeps its analysis in the account another root reads from.
type neighbour struct {
	account *shedding
	rows    relation.Snapshot
	kept    int64
}

func (n *neighbour) Load(context.Context, []string) (relation.Snapshot, error) {
	n.account.held++
	n.kept++
	return n.rows, nil
}
func (n *neighbour) Trim() bool {
	kept := n.kept
	n.account.held -= kept
	n.kept = 0
	return kept > 0
}
func (n *neighbour) LoadLimited(ctx context.Context, names []string) (relation.Snapshot, error) {
	return n.Load(ctx, names)
}

// Roots share one account. What a statement answers from one of them never
// depends on another having been read before.
func TestRootsAnswerAloneInOneAccount(t *testing.T) {
	full, narrow, limited := shedSnapshots()
	probe, _ := setup(t, &shedding{limit: 1 << 40})
	wide, err := probe.imageCost(t.Context(), full)
	testutil.FailErr(t, "measure image cost", err)
	s := &shedding{answers: []answer{{full, 10 * wide}, {narrow, 2 * wide}}, limited: limited, limit: 11 * wide}
	m, _ := setup(t, s)
	testutil.FailErr(t, "bind another root", m.Bind("other", "other", &neighbour{account: s, rows: limited}, s))
	for _, alias := range []string{"other", "main"} {
		m.Begin(t.Context())
		snap, err := m.Load(t.Context(), alias, []string{"calls"}, evidence.Scope{})
		testutil.FailErr(t, "read "+alias, err)
		if alias == "main" && len(snap.Tables["calls"]) != len(full.Tables["calls"]) {
			t.Fatalf("after another root: %d calls, alone %d", len(snap.Tables["calls"]), len(full.Tables["calls"]))
		}
		m.End()
	}
}
