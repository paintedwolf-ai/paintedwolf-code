package workerplacement

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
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
	} else if err != nil || branch == "" || placement.Base != base || placement.Reason != api.WorkspaceVolumeCannotClone {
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
			_, markerErr := readMarker(folder.Path)
			if err == nil || markerErr == nil || readErr != nil || string(content) != "keep" {
				t.Fatalf("took over unrelated folder: reserve=%v file=%q read=%v", err, content, readErr)
			}
			continue
		}
		testutil.FailErr(t, "reuse address", err)
		current, err := Load(state)
		testutil.FailErr(t, "load after restart", err)
		checkFreshRegistration(t, current, folder, *next.Folder)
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

func TestLastDepartureRacesNewReservation(t *testing.T) {
	state := t.TempDir()
	folder := placedFolder(t, state, "leaving")
	start := make(chan struct{})
	left := make(chan error, 1)
	go func() {
		<-start
		left <- ForgetBranch(t.Context(), state, "k", "leaving")
	}()
	close(start)
	next, err := reserve(t.Context(), testRequest(state, "arriving"), folder.Path, KindVolumeRoot)
	testutil.FailErr(t, "last departure", <-left)
	testutil.FailErr(t, "new reservation", err)
	root, placed, err := PhysicalBranchRoot(state, "k", "arriving")
	if err != nil || !placed || root != filepath.Join(next.Base, "k", "arriving") || !Reachable(*next.Folder) {
		t.Fatalf("new reservation lost: root=%q placed=%v err=%v", root, placed, err)
	}
}

func TestSharedFolderLifetimes(t *testing.T) {
	// Each job arrives once and departs once. Exercise every legal order.
	var visit func(string, [3]int)
	visit = func(order string, steps [3]int) {
		if len(order) == 6 {
			t.Run(order, func(t *testing.T) { checkFolderLifetime(t, order) })
			return
		}
		for i, count := range steps {
			if count < 2 {
				next := steps
				next[i]++
				visit(order+string("abc"[i]), next)
			}
		}
	}
	visit("", [3]int{})
}

func checkFolderLifetime(t *testing.T, order string) {
	t.Helper()
	state := t.TempDir()
	path := filepath.Join(t.TempDir(), enginepaths.WorkerPlacementDirName(os.Getuid(), state))
	active := make(map[string]Decision)
	for _, event := range order {
		job := string(event)
		if current, ok := active[job]; ok {
			if job == "a" {
				testutil.FailErr(t, "abandon probe", current.Rollback(t.Context(), state))
			} else {
				testutil.FailErr(t, "finish work", os.Remove(filepath.Join(current.Base, job)))
				testutil.FailErr(t, "forget worker", ForgetBranch(t.Context(), state, "k", job))
			}
			delete(active, job)
		} else {
			next, err := reserve(t.Context(), testRequest(state, job), path, KindVolumeRoot)
			testutil.FailErr(t, "reserve worker", err)
			if job != "a" {
				testutil.FailErr(t, "save work", os.WriteFile(filepath.Join(next.Base, job), []byte(job), 0o600))
			}
			active[job] = next
		}
		registry, err := Load(state)
		testutil.FailErr(t, "load shared registry", err)
		if len(registry.Branches) != len(active) || len(registry.Folders) != min(len(active), 1) {
			t.Fatalf("after %s: registry=%+v active=%v", job, registry, active)
		}
		if len(active) == 0 {
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatalf("folder survived last departure: %v", err)
			}
		}
		if len(active) != 0 {
			testutil.FailErr(t, "disconnect shared folder", os.Rename(path, path+".away"))
			volumes, err := OpenVolumes(state)
			testutil.FailErr(t, "open placements", err)
			rows := volumes.PlacedBranches()
			volumes.Close()
			if len(rows) != len(active) {
				t.Fatalf("disconnected users after %s: %+v err=%v", job, rows, err)
			}
			for _, row := range rows {
				if row.Available || row.Folder.ID != active[row.JobID].Folder.ID {
					t.Fatalf("wrong owner while disconnected: %+v", row)
				}
			}
			testutil.FailErr(t, "reconnect shared folder", os.Rename(path+".away", path))
		}
		for key, holder := range active {
			if registry.Branches[BranchKey("k", key)] != holder.Folder.ID || !Reachable(*holder.Folder) {
				t.Fatalf("lost registration for %s after %s: %+v", key, job, registry)
			}
			if key != "a" {
				data, err := os.ReadFile(filepath.Join(holder.Base, key))
				if err != nil || string(data) != key {
					t.Fatalf("lost %s's work after %s: data=%q err=%v", key, job, data, err)
				}
			}
		}
	}
}

func TestPlacementKeepsOneAddressWhenSourcesChange(t *testing.T) {
	state := t.TempDir()
	folder := placedFolder(t, state, "waiting")
	req := testRequest(state, "waiting")
	req.SourceRoots = []string{t.TempDir()}
	req.AttachedRoots = req.SourceRoots
	req.Probe = func(context.Context, string) (bool, error) { return false, nil }
	decision, err := Decide(t.Context(), req)
	testutil.FailErr(t, "resume with changed sources", err)
	if decision.Base != folder.BranchesRoot() || decision.Clonable || decision.Reason != api.WorkspaceVolumeCannotClone {
		t.Fatalf("unexpected address or clone support: %+v", decision)
	}
	req.AttachedRoots = []string{folder.VolumeRoot}
	if _, err := Decide(t.Context(), req); !errors.Is(err, ErrInsideAttachedRoot) {
		t.Fatalf("resuming inside attached root: %v", err)
	}
	req.AttachedRoots = req.SourceRoots
	testutil.FailErr(t, "detach volume", os.Rename(folder.Path, folder.Path+".away"))
	if _, err := Decide(t.Context(), req); err == nil {
		t.Fatal("chose a new folder while the old one was unavailable")
	}
	testutil.FailErr(t, "return volume", os.Rename(folder.Path+".away", folder.Path))
	root, placed, err := PhysicalBranchRoot(state, "k", "waiting")
	if err != nil || !placed || root != filepath.Join(folder.BranchesRoot(), "k", "waiting") {
		t.Fatalf("interrupted branch after refusal: root=%q placed=%v err=%v", root, placed, err)
	}
}

func TestReservationAfterStopWithOnlyEmptyDirectory(t *testing.T) {
	state := t.TempDir()
	folder := placedFolder(t, state, "old")
	testutil.FailErr(t, "save last departure", save(state, Registry{FormatVersion: registryFormat, Folders: []Folder{folder}}))
	testutil.FailErr(t, "remove branches", os.Remove(folder.BranchesRoot()))
	for name := range exclusionFiles() {
		if err := os.Remove(filepath.Join(folder.Path, name)); err != nil && !os.IsNotExist(err) {
			t.Fatalf("remove exclusion: %v", err)
		}
	}
	testutil.FailErr(t, "remove marker before stop", os.Remove(filepath.Join(folder.Path, markerFileName)))
	req := testRequest(state, "next")
	if _, err := reserve(t.Context(), req, t.TempDir(), KindVolumeRoot); err == nil {
		t.Fatal("took over an unrelated empty directory")
	}
	testutil.FailErr(t, "open to others", os.Chmod(folder.Path, 0o755))
	if _, err := reserve(t.Context(), req, folder.Path, KindVolumeRoot); !errors.Is(err, ErrFolderNotPrivate) {
		t.Fatalf("unprotected directory: %v", err)
	}
	testutil.FailErr(t, "make private", os.Chmod(folder.Path, 0o700))
	next, err := reserve(t.Context(), req, folder.Path, KindVolumeRoot)
	testutil.FailErr(t, "retry interrupted removal", err)
	registry, err := Load(state)
	testutil.FailErr(t, "read resumed registry", err)
	checkFreshRegistration(t, registry, folder, *next.Folder)
}

func checkFreshRegistration(t *testing.T, registry Registry, old, next Folder) {
	t.Helper()
	if prior, ok := registry.folder(old.ID); !ok || prior != old || Reachable(old) {
		t.Fatalf("misidentified earlier placement: %+v", registry)
	}
	if saved, ok := registry.folder(next.ID); !ok || saved != next || !Reachable(next) || len(registry.Folders) != 2 || registry.Branches[BranchKey("k", "next")] != next.ID {
		t.Fatalf("lost placement after interrupted deletion: %+v", registry)
	}
}
