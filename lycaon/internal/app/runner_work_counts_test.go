package app

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/enginework"
	"github.com/lycaon/lycaon/internal/testutil"
)

// A supervised runner that fails once is one start and two attempts.
func TestBackgroundRunnerCountsStartsAndAttempts(t *testing.T) {
	const name = "work-count-poller"
	app := &ServeApp{}
	var attempts atomic.Int32
	second := make(chan struct{})
	app.registerRunner(name, func(ctx context.Context) error {
		if attempts.Add(1) == 1 {
			return errors.New("first attempt fails")
		}
		close(second)
		<-ctx.Done()
		return ctx.Err()
	})
	app.runners.runners[0].retryDelay = func(int) time.Duration { return time.Millisecond }
	starts, tries := runnerStarts.Count(name), runnerAttempts.Count(name)
	if err := app.startRunners(context.Background()); err != nil {
		t.Fatalf("start runners: %v", err)
	}
	t.Cleanup(func() { app.stopRunnersWithin(context.Background()) })
	<-second
	if got := runnerStarts.Count(name) - starts; got != 1 {
		t.Fatalf("one start counted %d", got)
	}
	if got := runnerAttempts.Count(name) - tries; got != 2 {
		t.Fatalf("a restart after one failure counted %d attempts, want 2", got)
	}
}

// The snapshot runner exists only when the profile opts in, and without it the
// profile holds no snapshot.
func TestWorkSnapshotRunnerFollowsProfileSetting(t *testing.T) {
	dir := t.TempDir()
	if _, ok := workSnapshotRunner(dir); ok {
		t.Fatal("a profile without the setting registered the snapshot runner")
	}
	if _, err := os.Stat(filepath.Join(dir, enginework.SnapshotName)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("snapshot present without the setting: %v", err)
	}
	testutil.FailErr(t, "write settings", os.WriteFile(filepath.Join(dir, enginework.SettingsName),
		[]byte("diagnostics:\n  work_snapshot: true\n"), 0o600))
	if _, ok := workSnapshotRunner(dir); !ok {
		t.Fatal("a profile with the setting did not register the snapshot runner")
	}
}
