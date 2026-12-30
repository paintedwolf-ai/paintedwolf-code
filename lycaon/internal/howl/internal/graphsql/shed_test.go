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

func (s *shedding) Load(context.Context, []string) (relation.Snapshot, error) {
	s.loads++
	snapshot := s.limited
	for _, a := range s.answers {
		if s.held+a.analysis <= s.limit {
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
		"diagnostics": {{"resource_limit", "parse", "calls", "python", "a.py", nil, nil, nil, nil}},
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
		_, err := m.Load("main", []string{"calls"}, evidence.Scope{})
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
		_, err := m.Load("main", []string{"calls"}, evidence.Scope{})
		m.End()
		if errors.Is(err, ErrGeneration) != tc.changed || tc.changed && errors.Is(err, graph.ErrLimit) || err != nil && s.charged() != 0 {
			t.Fatalf("%s: err=%v source=%+v", tc.name, err, s)
		}
	}
}

func TestShedLoadFallsBackToLimitedAndCompactsHugeOmissions(t *testing.T) {
	// Build a LoadLimited snapshot with 200 per-file omissions whose image cost
	// exceeds the tight budget, while the collapsed root-level omission fits.
	manyCov := make([][]any, 0, 200)
	manyDiag := make([][]any, 0, 200)
	for i := range 200 {
		p := "dir/f" + string(rune('a'+i%26)) + string(rune('a'+(i/26)%26)) + ".go"
		manyCov = append(manyCov, []any{p, "definitions", int64(0), int64(0), nil})
		manyDiag = append(manyDiag, []any{"resource_limit", "parse", "definitions", "go", p, nil, nil, nil, nil})
	}
	hugeLimited := relation.Snapshot{
		ID: "g1",
		Tables: map[string][][]any{
			"snapshot":    {{int64(relation.SchemaVersion), "g1", "Draft", nil, nil}},
			"definitions": nil,
			"coverage":    manyCov,
			"diagnostics": manyDiag,
		},
	}

	probe, _ := setup(t, &shedding{limit: 1 << 40})
	manyCost, err := probe.imageCost(t.Context(), hugeLimited)
	testutil.FailErr(t, "measure huge limited cost", err)
	compactCost, err := probe.imageCost(t.Context(), collapseLimitedSnapshot(hugeLimited))
	testutil.FailErr(t, "measure compact limited cost", err)
	if !(manyCost > compactCost && compactCost > 0) {
		t.Fatalf("expected manyCost (%d) > compactCost (%d) > 0", manyCost, compactCost)
	}

	// Source whose Load fails directly with graph.ErrLimit (e.g. moduleInventory).
	s := &shedding{
		answers: []answer{{hugeLimited, manyCost * 10}},
		limited: hugeLimited,
		limit:   manyCost - 1, // too small for 200 per-file omissions, plenty for root-level omission
	}
	m, c := setup(t, s)
	m.Begin(t.Context())
	defer m.End()

	snap, err := m.Load("main", []string{"definitions"}, evidence.Scope{})
	testutil.FailErr(t, "Load should fall back to compact LoadLimited instead of stopping", err)
	if len(snap.Tables["coverage"]) != 1 || snap.Tables["coverage"][0][0] != "" || snap.Tables["coverage"][0][1] != "definitions" {
		t.Fatalf("compact coverage = %v, want single root-level definitions gap", snap.Tables["coverage"])
	}
	if len(snap.Tables["diagnostics"]) != 1 || snap.Tables["diagnostics"][0][0] != "resource_limit" {
		t.Fatalf("compact diagnostics = %v, want single resource_limit diagnostic", snap.Tables["diagnostics"])
	}
	var count int
	testutil.FailErr(t, "query definitions count", c.QueryRowContext(t.Context(), "SELECT count(*) FROM definitions").Scan(&count))
	if count != 0 {
		t.Fatalf("count = %d, want 0", count)
	}
	if s.fallback != 1 || m.Work().Limited != 1 {
		t.Fatalf("fallback=%d limited=%d, want 1/1", s.fallback, m.Work().Limited)
	}
}
