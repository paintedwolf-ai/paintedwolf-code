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
// depends on the inventory and the budget, never on which finished first.
func TestSummaryAdmissionIgnoresFinishOrder(t *testing.T) {
	files, index := map[string]string{}, map[string]int{}
	for i := range 40 {
		name := fmt.Sprintf("m%02d.py", i)
		files[name], index[name] = strings.Repeat("x", 1+(i*7919)%(64<<10)), i
	}
	orders := map[string]func(File) time.Duration{
		"in order":      func(f File) time.Duration { return time.Duration(index[f.Path]) * time.Second },
		"later first":   func(f File) time.Duration { return time.Duration(len(files)-index[f.Path]) * time.Second },
		"larger first":  func(f File) time.Duration { return time.Hour - time.Duration(f.Size)*time.Millisecond },
		"smaller first": func(f File) time.Duration { return time.Duration(f.Size) * time.Millisecond },
	}
	// A statement's working account and the account of the shared cache are
	// separate, and either can be the tight one.
	for _, tight := range []string{"statement", "cache"} {
		t.Run(tight, func(t *testing.T) {
			load := func(limit int64, delay func(File) time.Duration) (answer []string, peak int64) {
				synctest.Test(t, func(t *testing.T) {
					statement, retained := &tightBudget{limit: 1 << 40}, &tightBudget{limit: 1 << 40}
					b := map[string]*tightBudget{"statement": statement, "cache": retained}[tight]
					b.limit = limit
					cache := NewCacheWithBudget(retained)
					src := NewSourceWithBudget(cache, fixture(files), &finishOrderParser{delay: delay}, statement)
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
			whole, peak := load(1<<40, orders["in order"])
			partial := 0
			const steps = 48
			for step := range int64(steps) {
				limit := peak * (step + 1) / steps
				want, _ := load(limit, orders["in order"])
				if !slices.Equal(want, whole) {
					partial++
				}
				for name, delay := range orders {
					if got, _ := load(limit, delay); !slices.Equal(got, want) {
						t.Errorf("limit %d of %d, %s: %v\nin order: %v", limit, peak, name, got, want)
					}
				}
			}
			if partial == 0 {
				t.Error("no limit left a file out")
			}
		})
	}
}
