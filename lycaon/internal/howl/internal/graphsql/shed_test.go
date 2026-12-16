package graphsql

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/internal/evidence"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

// shedding holds reusable analysis in the same account as the SQL image.
type shedding struct {
	full, limited          relation.Snapshot
	next                   string
	limit, held, retained  int64
	request                int64
	loads, trims, fallback int
}

func (s *shedding) Load(context.Context, []string) (relation.Snapshot, error) {
	s.loads++
	return s.full, nil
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
	if s.next != "" {
		s.limited.ID = s.next
	}
	return s.limited, nil
}
func (s *shedding) Reserve(_ context.Context, _ string, n int64) (func(), error) {
	s.request = n
	if s.held+n > s.limit {
		return nil, graph.ErrLimit
	}
	s.held += n
	return func() { s.held -= n }, nil
}
func (s *shedding) charged() int64 { return s.held - s.retained }
func (s *shedding) loaded() int    { return s.loads }

func TestShedAtImageLimits(t *testing.T) {
	full := relation.Snapshot{ID: "1", Tables: map[string][][]any{
		"calls":       {{"a.f", "b.g", "a.py", int64(1), int64(1), "s1", "o1", "t1", int64(2), "return", "python"}},
		"coverage":    {{"a.py", "calls", int64(1), int64(3), int64(0)}},
		"diagnostics": {},
	}}
	limited := relation.Snapshot{ID: "1", Tables: map[string][][]any{
		"calls":       {},
		"coverage":    {{"a.py", "calls", int64(0), int64(0), nil}},
		"diagnostics": {{"resource_limit", "parse", "calls", "python", "a.py", nil, nil, nil, nil}},
	}}
	measure := func(snapshot relation.Snapshot) int64 {
		s := &shedding{full: snapshot, limit: 1 << 40}
		m, _ := setup(t, s)
		m.Begin(t.Context())
		if _, err := m.Load("main", []string{"calls"}, evidence.Scope{}); err != nil {
			t.Fatalf("measure: %v", err)
		}
		m.End()
		return s.request
	}
	image, fallback := measure(full), measure(limited)
	const retained = 4096
	for _, step := range []struct {
		limit                   int64
		rows, trims, limitedRun int
		typed                   bool
	}{
		{retained + image, 1, 0, 0, false},
		{retained + image - 1, 1, 1, 0, false},
		{image, 1, 1, 0, false},
		{image - 1, 0, 1, 1, false},
		{fallback, 0, 1, 1, false},
		{fallback - 1, 0, 1, 1, true},
	} {
		s := &shedding{full: full, limited: limited, limit: step.limit, held: retained, retained: retained}
		m, c := setup(t, s)
		m.Begin(t.Context())
		_, err := m.Load("main", []string{"calls"}, evidence.Scope{})
		work := m.Work()
		if step.typed {
			if !errors.Is(err, graph.ErrLimit) || s.trims != step.trims || s.fallback != step.limitedRun {
				t.Fatalf("limit %d: err=%v trims=%d fallback=%d", step.limit, err, s.trims, s.fallback)
			}
			m.End()
			continue
		}
		var rows int
		if err == nil {
			err = c.QueryRowContext(t.Context(), "SELECT count(*) FROM calls").Scan(&rows)
		}
		if err != nil || rows != step.rows || s.trims != step.trims || s.fallback != step.limitedRun || work.Trimmed != int64(step.trims) || work.Limited != int64(step.limitedRun) || s.loads != 1 {
			t.Fatalf("limit %d (image %d, fallback %d): rows=%d err=%v source=%+v work=%+v", step.limit, image, fallback, rows, err, s, work)
		}
		m.End()
	}
}

// A generation published between the full and limited loads is a stale read.
func TestShedAcrossGenerationChange(t *testing.T) {
	full := relation.Snapshot{ID: "1", Tables: map[string][][]any{
		"calls":       {{"a.f", "b.g", "a.py", int64(1), int64(1), "s1", "o1", "t1", int64(2), "return", "python"}},
		"coverage":    {{"a.py", "calls", int64(1), int64(3), int64(0)}},
		"diagnostics": {},
	}}
	limited := relation.Snapshot{ID: "1", Tables: map[string][][]any{
		"calls":       {},
		"coverage":    {{"a.py", "calls", int64(0), int64(0), nil}},
		"diagnostics": {{"resource_limit", "parse", "calls", "python", "a.py", nil, nil, nil, nil}},
	}}
	for _, next := range []string{"", "2"} {
		s := &shedding{full: full, limited: limited, next: next, limit: 1}
		m, _ := setup(t, s)
		m.Begin(t.Context())
		_, err := m.Load("main", []string{"calls"}, evidence.Scope{})
		work := m.Work()
		m.End()
		changed := next != ""
		published := int64(1)
		if changed {
			published = 0
		}
		if s.fallback != 1 || errors.Is(err, ErrGeneration) != changed || errors.Is(err, graph.ErrLimit) == changed || work.Limited != published || s.held != 0 {
			t.Fatalf("next %q: err=%v source=%+v work=%+v", next, err, s, work)
		}
	}
}
