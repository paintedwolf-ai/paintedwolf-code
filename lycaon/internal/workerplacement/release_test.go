package workerplacement

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestFailedProbePreservesAnotherWorkersBranch(t *testing.T) {
	for _, canceled := range []bool{true, false} {
		t.Run(map[bool]string{true: "canceled", false: "unsupported"}[canceled], func(t *testing.T) {
			checkSharedBranch(t, canceled)
		})
	}
}

func checkSharedBranch(t *testing.T, canceled bool) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	state := t.TempDir()
	base := enginepaths.WorkerBranchesRootUnder(state)
	volume := Volume{Root: t.TempDir()}
	var branch string
	req := Request{StateRoot: state, StateBranches: base}
	req.Probe = func(ctx context.Context, dir string) (bool, error) {
		// The second worker qualifies and records its branch before the first probe returns.
		other := Request{StateRoot: state, StateBranches: base, Probe: func(context.Context, string) (bool, error) {
			return true, nil
		}}
		placement, err := atVolumeRoot(ctx, other, base, volume)
		testutil.FailErr(t, "qualify second worker", err)
		if placement.Folder == nil || placement.Base != dir || !placement.Clonable {
			t.Fatalf("second worker did not reuse %q: %+v", dir, placement)
		}
		testutil.FailErr(t, "record branch", RecordBranch(ctx, state, placement.Folder.ID, "project", "worker"))
		branch = filepath.Join(dir, "project", "worker")
		testutil.FailErr(t, "create branch", os.MkdirAll(branch, 0o700))
		testutil.FailErr(t, "save work", os.WriteFile(filepath.Join(branch, "edit"), []byte("saved"), 0o600))
		if canceled {
			cancel()
			return false, ctx.Err()
		}
		return false, nil
	}
	placement, err := atVolumeRoot(ctx, req, base, volume)
	if canceled {
		if !errors.Is(err, context.Canceled) || branch == "" {
			t.Fatalf("expected cancellation after sharing the folder: err=%v branch=%q", err, branch)
		}
	} else if err != nil || branch == "" || placement.Base != base || placement.Reason != ReasonVolumeCannotClone {
		t.Fatalf("first worker did not fall back after sharing the folder: %+v", placement)
	}
	path, placed, err := PhysicalBranchRoot(state, "project", "worker")
	testutil.FailErr(t, "resolve surviving worker", err)
	if !placed || path != branch {
		t.Errorf("branch lost its placement: got %q (placed=%v), want %q", path, placed, branch)
	}
	if data, err := os.ReadFile(filepath.Join(branch, "edit")); err != nil || string(data) != "saved" {
		t.Errorf("branch lost its edit: data=%q err=%v", data, err)
	}
}

func TestFailedProbeKeepsFolderRegisteredWhenRemovalFails(t *testing.T) {
	state := t.TempDir()
	base := enginepaths.WorkerBranchesRootUnder(state)
	volume := Volume{Root: t.TempDir()}
	var folder string
	req := Request{StateRoot: state, StateBranches: base}
	req.Probe = func(_ context.Context, dir string) (bool, error) {
		folder = filepath.Dir(dir)
		testutil.FailErr(t, "take folder offline", os.Rename(folder, folder+".away"))
		return false, nil
	}
	if _, err := atVolumeRoot(t.Context(), req, base, volume); err == nil || folder == "" {
		t.Fatalf("expected release to fail while the folder is offline: folder=%q err=%v", folder, err)
	}
	testutil.FailErr(t, "bring folder back", os.Rename(folder+".away", folder))
	available, err := AvailableFolders(state)
	testutil.FailErr(t, "find returned folder", err)
	if len(available) != 1 || available[0].Path != folder {
		t.Errorf("returned folder %q missing from registry: %+v", folder, available)
	}
	report, err := Purge(t.Context(), state)
	testutil.FailErr(t, "retry cleanup", err)
	if _, err := os.Lstat(folder); !os.IsNotExist(err) {
		t.Errorf("retry left the returned folder behind: report=%+v err=%v", report, err)
	}
}
