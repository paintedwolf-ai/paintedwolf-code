package workspace

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/testutil"
)

type fixedDigestBudget struct {
	mu    sync.Mutex
	limit int64
	used  int64
}

func (b *fixedDigestBudget) Reserve(_ context.Context, _ string, n int64) (func(), error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.used+n > b.limit {
		return nil, errors.New("budget exhausted")
	}
	b.used += n
	released := false
	return func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		if !released {
			released = true
			b.used -= n
		}
	}, nil
}

type digestTestRegistry struct{ inv Inventory }

func (r digestTestRegistry) WithInventory(_ context.Context, fn func(Inventory) error) error {
	return fn(r.inv)
}

func TestDigestCacheEvictsUnderBudgetAndDrainsOnDirectoryClose(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	entry := FileDigest{
		Observation: fspath.FileObservation{Size: 10, Known: true},
		Settled:     true,
		Digest:      "abc",
		Lang:        "go",
		Size:        10,
	}
	cost := digestEntryBytes(digestKey{rootID: "r1", path: "/a.go"}, entry)
	budget := &fixedDigestBudget{limit: cost}

	dir := NewDirectory(filepath.Join(t.TempDir(), "session"), func() error { return nil })
	scope := Scope{Project: "p", Session: "s", Actor: "reader"}
	reg := digestTestRegistry{Inventory{Scope: scope, Roots: []Root{{ID: "r1", Label: "root", Visible: true, ReadOnly: true, Authority: "visible"}}}}
	frame, err := dir.Capture(ctx, reg, scope)
	testutil.FailErr(t, "capture frame", err)

	cache, err := frame.DigestCache(budget)
	testutil.FailErr(t, "digest cache", err)

	cache.Put(ctx, "r1", "/a.go", entry)
	if _, ok := cache.Get("r1", "/a.go"); !ok {
		t.Fatal("expected /a.go in cache")
	}
	// Adding a second entry evicts the oldest so the budget is never exceeded.
	cache.Put(ctx, "r1", "/b.go", entry)
	if _, ok := cache.Get("r1", "/a.go"); ok {
		t.Fatal("expected /a.go evicted under tight budget")
	}
	if _, ok := cache.Get("r1", "/b.go"); !ok {
		t.Fatal("expected /b.go in cache")
	}

	testutil.FailErr(t, "close directory", dir.Close())
	if _, ok := cache.Get("r1", "/b.go"); ok {
		t.Fatal("expected cache drained on Directory.Close")
	}
	if budget.used != 0 {
		t.Fatalf("budget.used = %d after Close, want 0", budget.used)
	}
}
