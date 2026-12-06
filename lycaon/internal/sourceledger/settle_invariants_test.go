package sourceledger

import (
	"context"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/sourcesnapshot"
	"github.com/lycaon/lycaon/internal/testutil"
)

// TestCommandWindowStartInventoryContainsEveryEarlierWrite verifies I2 (and I1)
// for command window start anchoring: over generated bursts of creates, writes,
// renames, deletes, and nested directories issued with no pause before
// OpenCommandWindow on a watched root with a provable barrier, the start
// inventory named by the window equals the tree on disk and takes zero timed waits.
func TestCommandWindowStartInventoryContainsEveryEarlierWrite(t *testing.T) {
	ctx := t.Context()
	ledger := openDiskLedger(t)
	store := ledger.store
	root := ledger.root
	t.Cleanup(func() { _ = store.Snapshots.Close() })

	// Enable real start settlement (openDiskLedger zeroes it for synthetic tests).
	store.Commands.startUnprovenGrace = windowStartUnprovenGrace
	store.Commands.startQuietWait = windowStartQuietWait

	writeRootFile(t, root, "seed.go", "package seed\n")
	repochangetest.Watch(t, root)
	repochangetest.Acquire(t)

	var waits atomic.Int64
	restoreWait := repochange.UseQuietWait(func(waitCtx context.Context, d time.Duration) bool {
		waits.Add(1)
		timer := time.NewTimer(d)
		select {
		case <-waitCtx.Done():
			timer.Stop()
			return false
		case <-timer.C:
			return true
		}
	})
	t.Cleanup(restoreWait)

	rng := rand.New(rand.NewPCG(301, 302))
	live := []string{"seed.go"}
	seq := 0

	for round := range 10 {
		burstSize := 1 + rng.IntN(5)
		for range burstSize {
			seq++
			op := rng.IntN(5)
			switch {
			case op == 0 || len(live) == 0:
				rel := fmt.Sprintf("cmd_%03d.go", seq)
				writeRootFile(t, root, rel, fmt.Sprintf("package cmd // %d\n", seq))
				live = append(live, rel)
			case op == 1:
				rel := fmt.Sprintf("dir_%d/sub_%d/cmd_%03d.go", rng.IntN(3), rng.IntN(2), seq)
				writeRootFile(t, root, rel, fmt.Sprintf("package sub // %d\n", seq))
				live = append(live, rel)
			case op == 2:
				idx := rng.IntN(len(live))
				writeRootFile(t, root, live[idx], fmt.Sprintf("package cmd // edit %d\n", seq))
			case op == 3:
				idx := rng.IntN(len(live))
				oldRel := live[idx]
				newRel := fmt.Sprintf("mv_%d/c_%03d.go", rng.IntN(3), seq)
				newAbs := filepath.Join(root, filepath.FromSlash(newRel))
				testutil.FailErr(t, "mkdir rename target", os.MkdirAll(filepath.Dir(newAbs), 0o755))
				testutil.FailErr(t, "rename", os.Rename(filepath.Join(root, filepath.FromSlash(oldRel)), newAbs))
				live[idx] = newRel
			default:
				idx := rng.IntN(len(live))
				testutil.FailErr(t, "remove", os.Remove(filepath.Join(root, filepath.FromSlash(live[idx]))))
				live = append(live[:idx], live[idx+1:]...)
			}
		}

		window := openTestWindow(t, store, ctx, root, fmt.Sprintf("echo round-%d", round))
		startSnapID := window.window.currentStart()

		want := make(map[string]string)
		err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() {
				return err
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			want[filepath.ToSlash(rel)] = sourceblob.ContentSHA(data)
			return nil
		})
		testutil.FailErr(t, "walk disk", err)

		got := make(map[string]string)
		testutil.FailErr(t, "read start snapshot", store.Snapshots.ForEachEntry(ctx, startSnapID, func(entry sourcesnapshot.Entry) error {
			got[entry.Path] = entry.SHA256
			return nil
		}))

		testutil.FailErr(t, "close window", window.Close(ctx))
		<-window.Settled()

		if len(got) != len(want) {
			t.Fatalf("round %d start inventory count = %d, want %d\ngot=%v\nwant=%v", round, len(got), len(want), got, want)
		}
		for path, wantHash := range want {
			if got[path] != wantHash {
				t.Fatalf("round %d path %q hash = %q, want %q", round, path, got[path], wantHash)
			}
		}
	}

	if got := waits.Load(); got != 0 {
		t.Fatalf("timed waits taken on proven command window starts = %d, want 0", got)
	}
}
