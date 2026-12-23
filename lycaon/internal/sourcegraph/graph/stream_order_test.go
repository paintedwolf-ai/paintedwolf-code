package graph

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// finishOrderParser lets a test choose which of the files parsed together
// finishes first.
type finishOrderParser struct {
	countedParser
	delay func(File) time.Duration
}

func (p *finishOrderParser) Parse(ctx context.Context, f File, b []byte) (Syntax, error) {
	time.Sleep(p.delay(f))
	return p.countedParser.Parse(ctx, f, b)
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
	index := map[string]int{}
	inventory := func(size func(i int) int) map[string]string {
		files := map[string]string{}
		for i := range count {
			name := fmt.Sprintf("m%02d.py", i)
			files[name], index[name] = strings.Repeat("x", size(i)), i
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
	// A statement's working account and the account of the shared cache are
	// separate, and either can be the tight one.
	load := func(t *testing.T, files map[string]string, tight string, limit int64, o order) (answer []string, peak int64) {
		synctest.Test(t, func(t *testing.T) {
			statement, retained := &tightBudget{limit: 1 << 40}, &tightBudget{limit: 1 << 40}
			b := map[string]*tightBudget{"statement": statement, "cache": retained}[tight]
			b.limit = limit
			cache := NewCacheWithBudget(retained)
			parser := &finishOrderParser{delay: o.parse}
			view := &startOrderView{fixture(files), time.Now(), o.start}
			if o.warm {
				earlier := NewSourceWithBudget(cache, view, parser, &tightBudget{limit: 1 << 40})
				_, err := earlier.LoadCallee(t.Context(), []string{"calls"}, "lib.f")
				if err != nil && !errors.Is(err, ErrLimit) {
					t.Fatalf("limit %d: earlier statement: %v", limit, err)
				}
				earlier.Close()
			}
			src := NewSourceWithBudget(cache, view, parser, statement)
			snap, err := src.LoadCallee(t.Context(), []string{"calls"}, "lib.f")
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
	for _, tc := range []struct {
		name, tight string
		files       map[string]string
		limit       func(peak, step int64) int64
	}{
		{"statement", "statement", inventory(func(i int) int { return 1 + (i*7919)%(64<<10) }), func(peak, step int64) int64 { return peak * (step + 1) / 48 }},
		{"cache", "cache", inventory(func(i int) int { return 1 + (i*7919)%(64<<10) }), func(peak, step int64) int64 { return peak * (step + 1) / 48 }},
		// Reading equal files costs the same each time, so what earlier files
		// left charged decides which of them still fit.
		{"equal files", "statement", inventory(func(int) int { return 100 }), func(peak, step int64) int64 { return peak - step*512 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			whole, peak := load(t, tc.files, tc.tight, 1<<40, alone)
			partial := 0
			for step := range int64(48) {
				limit := tc.limit(peak, step)
				want, _ := load(t, tc.files, tc.tight, limit, alone)
				if !slices.Equal(want, whole) {
					partial++
				}
				for name, o := range orders {
					if got, _ := load(t, tc.files, tc.tight, limit, o); !slices.Equal(got, want) {
						t.Errorf("limit %d of %d, %s: %v\none at a time: %v", limit, peak, name, got, want)
					}
				}
			}
			if partial == 0 {
				t.Error("no limit left a file out")
			}
		})
	}
}
