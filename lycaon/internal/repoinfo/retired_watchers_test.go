package repoinfo_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repoinfo"
	repotest "github.com/lycaon/lycaon/internal/testsetup/repoinfo"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Another engine in the process can end the last watcher lifetime. Its
// retired registry holds no streams, so briefs settle on the unwatched rule.
func TestBriefSettlesAfterTheLastWatcherLifetimeEnds(t *testing.T) {
	release := repochange.AcquireWatcherLifetime()
	testutil.FailErr(t, "end the last watcher lifetime", release(t.Context()))
	dir := t.TempDir()
	testutil.FailErr(t, "write", os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n"), 0o644))
	brief := repotest.AwaitBrief(t, repotest.NewProvider(t), dir)
	if !repoinfo.Current(brief) || brief.FileCount != 1 {
		t.Fatalf("brief = %+v", *brief)
	}
}
