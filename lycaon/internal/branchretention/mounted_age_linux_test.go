//go:build linux

package branchretention

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testvolume"
	"github.com/lycaon/lycaon/internal/workspace"
)

func TestSweepDoesNotAgeAMountThatGoesAway(t *testing.T) {
	volume, ran := testvolume.New(t, testvolume.Movable)
	if ran {
		return
	}
	base, project := t.TempDir(), t.TempDir()
	now := time.Now().Truncate(time.Second)
	trees := plantTrees(t, base, project, []fixtureTree{{jobID: "sealed", lastUsed: now, bytes: 20}})
	root := trees["sealed"]
	testutil.FailErr(t, "mount worker", unix.Mount(volume.Root, root, "", unix.MS_BIND, ""))
	listed, err := workspace.ListJobTrees(t.Context(), base)
	if err != nil || len(listed) != 1 {
		t.Fatalf("listed = %+v err=%v", listed, err)
	}
	mounted, err := workspace.MeasureJobTree(t.Context(), base, listed[0])
	if err != nil || !mounted.LastUsed.Equal(now) {
		t.Fatalf("mounted use stamp: %+v err=%v", mounted, err)
	}
	testutil.FailErr(t, "remove stamp", os.Remove(filepath.Join(enginepaths.MetaDirForBranchRoot(root), "LAST_USED")))
	deps := Deps{
		BranchRoot: base,
		Jobs: func(context.Context) (map[string]JobState, error) {
			testutil.FailErr(t, "unmount after inventory", unix.Unmount(root, 0))
			return map[string]JobState{"sealed": {Sealed: true}}, nil
		},
		Evict: func(ctx context.Context, root string) error {
			return workspace.EvictJobTree(ctx, filepath.Dir(base), root, nil)
		},
	}
	report, err := Sweep(t.Context(), deps, Config{IdleAge: time.Hour, BudgetBytes: 1 << 20, SweepInterval: time.Hour})
	if present, readErr := workspace.BranchTreePresent(root); readErr != nil || err != nil || report.Skipped != 1 || report.EvictedIdle != 0 || !present {
		t.Fatalf("unmounted during sweep: %+v err=%v", report, err)
	}
}
