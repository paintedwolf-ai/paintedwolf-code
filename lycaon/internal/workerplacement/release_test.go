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
	for _, outcome := range []string{"canceled", "unsupported"} {
		for _, stage := range []string{"reserved", "written"} {
			t.Run(outcome+"/"+stage, func(t *testing.T) {
				checkSharedBranch(t, outcome == "canceled", stage == "written")
			})
		}
	}
}

func checkSharedBranch(t *testing.T, canceled, written bool) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	state := t.TempDir()
	base := enginepaths.WorkerBranchesRootUnder(state)
	volume := Volume{Root: t.TempDir()}
	var branch string
	req := testRequest(state, "first")
	req.Probe = func(ctx context.Context, dir string) (bool, error) {
		// The second worker qualifies and records its branch before the first probe returns.
		other := testRequest(state, "worker")
		other.Probe = func(context.Context, string) (bool, error) { return true, nil }
		placement, err := atVolumeRoot(ctx, other, base, volume)
		testutil.FailErr(t, "qualify second worker", err)
		if placement.Folder == nil || placement.Base != dir || !placement.Clonable {
			t.Fatalf("second worker did not reuse %q: %+v", dir, placement)
		}
		branch = filepath.Join(dir, "k", "worker")
		if written {
			testutil.FailErr(t, "create branch", os.MkdirAll(branch, 0o700))
			testutil.FailErr(t, "save work", os.WriteFile(filepath.Join(branch, "edit"), []byte("saved"), 0o600))
		}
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
	path, placed, err := PhysicalBranchRoot(state, "k", "worker")
	testutil.FailErr(t, "resolve surviving worker", err)
	if !placed || path != branch {
		t.Errorf("branch lost its placement: got %q (placed=%v), want %q", path, placed, branch)
	}
	if !written {
		testutil.FailErr(t, "create project in reserved folder", os.Mkdir(filepath.Dir(branch), 0o700))
		testutil.FailErr(t, "start reserved branch", os.Mkdir(branch, 0o700))
		return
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
	req := testRequest(state, "first")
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

func TestResumeReservedBranchBeforeItsFirstFile(t *testing.T) {
	state := t.TempDir()
	folder := placedFolder(t, state, "waiting")
	req := testRequest(state, "waiting")
	volume := Volume{Root: folder.VolumeRoot}
	req.Probe = func(context.Context, string) (bool, error) { return false, context.Canceled }
	if _, err := atVolumeRoot(t.Context(), req, req.StateBranches, volume); !errors.Is(err, context.Canceled) {
		t.Fatalf("retry probe error = %v", err)
	}
	other, err := reserve(t.Context(), testRequest(state, "other"), folder.Path, KindVolumeRoot)
	testutil.FailErr(t, "reserve another branch", err)
	testutil.FailErr(t, "abandon other branch", other.Rollback(t.Context(), state))
	if !Reachable(folder) {
		t.Fatal("another worker released the interrupted reservation")
	}
	req.Probe = func(context.Context, string) (bool, error) { return true, nil }
	resumed, err := atVolumeRoot(t.Context(), req, req.StateBranches, volume)
	testutil.FailErr(t, "resume interrupted preparation", err)
	if resumed.Folder == nil || resumed.Folder.ID != folder.ID {
		t.Fatalf("resume moved the branch: %+v", resumed)
	}
	testutil.FailErr(t, "finish", ForgetBranch(t.Context(), state, "k", "waiting"))
	if _, err := os.Lstat(folder.Path); !os.IsNotExist(err) {
		t.Fatalf("finished folder still present: %v", err)
	}
}

func TestReservationAfterStopBeforeSavingRemoval(t *testing.T) {
	for _, replacement := range []bool{false, true} {
		state := t.TempDir()
		folder := placedFolder(t, state, "old")
		registry := Registry{FormatVersion: registryFormat, Folders: []Folder{folder}}
		testutil.FailErr(t, "persist last departure", save(state, registry))
		testutil.FailErr(t, "remove empty folder", removeUnusedFolder(folder))
		if replacement {
			testutil.FailErr(t, "create unrelated folder", os.Mkdir(folder.Path, 0o700))
			testutil.FailErr(t, "write unrelated file", os.WriteFile(filepath.Join(folder.Path, "mine"), []byte("keep"), 0o600))
		}
		next, err := reserve(t.Context(), testRequest(state, "next"), folder.Path, KindVolumeRoot)
		if replacement {
			content, readErr := os.ReadFile(filepath.Join(folder.Path, "mine"))
			if err == nil || FolderPresent(folder.Path) || readErr != nil || string(content) != "keep" {
				t.Fatalf("took over unrelated folder: reserve=%v file=%q read=%v", err, content, readErr)
			}
			continue
		}
		testutil.FailErr(t, "reuse address", err)
		current, err := Load(state)
		testutil.FailErr(t, "load after restart", err)
		if len(current.Folders) != 1 || !Reachable(*next.Folder) || current.Branches[BranchKey("k", "next")] != current.Folders[0].ID {
			t.Fatalf("inconsistent registration after restart: %+v", current)
		}
	}
}

func TestUnknownContentsPreventAutomaticRemoval(t *testing.T) {
	state := t.TempDir()
	folder := placedFolder(t, state, "last")
	unrecorded := filepath.Join(folder.BranchesRoot(), "project", "lost", "work")
	testutil.FailErr(t, "make unrecorded branch", os.MkdirAll(filepath.Dir(unrecorded), 0o700))
	testutil.FailErr(t, "save edit", os.WriteFile(unrecorded, []byte("keep"), 0o600))
	if err := ForgetBranch(t.Context(), state, "k", "last"); err == nil {
		t.Fatal("unrecognized contents were not reported")
	}
	registry, err := Load(state)
	testutil.FailErr(t, "read retained folder", err)
	data, err := os.ReadFile(unrecorded)
	if err != nil || string(data) != "keep" || len(registry.Branches) != 0 || len(registry.Folders) != 1 || !Reachable(folder) {
		t.Fatalf("retained registry = %+v, edit=%q err=%v", registry, data, err)
	}
	report, err := Purge(t.Context(), state)
	testutil.FailErr(t, "explicitly purge", err)
	if len(report.Removed) != 1 || report.Removed[0] != folder.Path {
		t.Fatalf("purge report = %+v", report)
	}
}
