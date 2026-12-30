package main

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestOpenWatchCountWaitsForQueuedEventsAndPreservesOverflow(t *testing.T) {
	dir := t.TempDir()
	const fileCount = 50
	paths := make([]string, fileCount)
	for i := range fileCount {
		p := filepath.Join(dir, fmt.Sprintf("f-%02d.txt", i))
		testutil.FailErr(t, "seed watched file", os.WriteFile(p, []byte("x"), 0o600))
		paths[i] = p
	}

	watch, err := watchOpens(dir)
	testutil.FailErr(t, "start openWatch", err)
	defer func() { _ = watch.Close() }()

	for _, p := range paths {
		f, err := os.Open(p)
		testutil.FailErr(t, "open watched file", err)
		testutil.FailErr(t, "close watched file", f.Close())
	}

	// Count must drain queued kernel events through its own end-mark barrier before returning.
	if got := watch.Count(); got < fileCount {
		t.Fatalf("openWatch.Count() = %d, want at least %d", got, fileCount)
	}

	watch.overflow.Store(true)
	if got := watch.Count(); got != -1 {
		t.Fatalf("openWatch.Count() after overflow = %d, want -1", got)
	}
	watch.overflow.Store(false)
	testutil.FailErr(t, "close openWatch", watch.Close())
	if got := watch.Count(); got != -1 {
		t.Fatalf("openWatch.Count() after close = %d, want -1", got)
	}
}
