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

func TestPlacementIdentifiesReturnedVolumeByMarker(t *testing.T) {
	for _, replacement := range []string{"missing", "empty", "marked"} {
		t.Run(replacement, func(t *testing.T) {
			state := t.TempDir()
			first := placedFolder(t, state, "first")
			savePlacementEdit(t, first, "first")
			testutil.FailErr(t, "detach first", os.Rename(first.Path, first.Path+".first"))
			if replacement != "missing" {
				testutil.FailErr(t, "create empty folder", os.Mkdir(first.Path, 0o700))
			}
			if replacement == "marked" {
				testutil.FailErr(t, "mark second folder", writeMarker(openTestFolder(t, first.Path), "second-marker", state))
			}
			req := testRequest(state, "second")
			req.Probe = func(context.Context, string) (bool, error) { return true, nil }
			next, err := atVolumeRoot(t.Context(), req, req.StateBranches, Volume{Root: first.VolumeRoot})
			testutil.FailErr(t, "start second worker", err)
			if replacement == "empty" {
				if next.Folder != nil || next.Reason != api.WorkspacePlacementFolderUnrecognized || next.Base != req.StateBranches {
					t.Fatalf("adopted a different disk's empty folder: %+v", next)
				}
				testutil.FailErr(t, "remove foreign empty folder", os.Remove(first.Path))
				next, err = atVolumeRoot(t.Context(), req, req.StateBranches, Volume{Root: first.VolumeRoot})
				testutil.FailErr(t, "start after foreign folder leaves", err)
			}
			if next.Folder == nil || next.Folder.ID == first.ID || next.Folder.Path != first.Path ||
				replacement == "marked" && next.Folder.ID != "second-marker" {
				t.Fatalf("second worker lost its location: %+v", next)
			}
			savePlacementEdit(t, *next.Folder, "second")
			checkMountedWorker(t, state, "second", *next.Folder)
			testutil.FailErr(t, "detach second", os.Rename(first.Path, first.Path+".second"))
			testutil.FailErr(t, "return first", os.Rename(first.Path+".first", first.Path))
			checkMountedWorker(t, state, "first", first)
			report, err := Purge(t.Context(), state)
			testutil.FailErr(t, "purge only the first disk", err)
			if len(report.Removed) != 1 || len(report.Unavailable) != 1 {
				t.Fatalf("wrong purge report: %+v", report)
			}
			testutil.FailErr(t, "return second", os.Rename(first.Path+".second", first.Path))
			checkPlacementEdit(t, state, "second")
		})
	}
}

func savePlacementEdit(t *testing.T, folder Folder, job string) {
	t.Helper()
	tree := filepath.Join(folder.BranchesRoot(), "k", job)
	testutil.FailErr(t, "create branch", os.MkdirAll(tree, 0o700))
	testutil.FailErr(t, "save edit", os.WriteFile(filepath.Join(tree, "edit"), []byte(job), 0o600))
}

func checkPlacementEdit(t *testing.T, state, job string) {
	t.Helper()
	tree, placed, err := PhysicalBranchRoot(state, "k", job)
	testutil.FailErr(t, "find branch", err)
	edit, err := os.ReadFile(filepath.Join(tree, "edit"))
	if err != nil || !placed || string(edit) != job {
		t.Fatalf("wrong edit for %s: %q placed=%v err=%v", job, edit, placed, err)
	}
}

func checkMountedWorker(t *testing.T, state, job string, folder Folder) {
	t.Helper()
	available, err := AvailableFolders(state)
	if err != nil || len(available) != 1 || available[0].ID != folder.ID {
		t.Fatalf("folders for %s: %+v err=%v", job, available, err)
	}
	volumes, err := OpenVolumes(state)
	testutil.FailErr(t, "open placements", err)
	rows := volumes.PlacedBranches()
	volumes.Close()
	if len(rows) != 2 {
		t.Fatalf("branch rows: %+v err=%v", rows, err)
	}
	for _, row := range rows {
		present, err := BranchAvailable(state, row.Root)
		if err != nil || present != row.Available || row.Available != (row.JobID == job) {
			t.Fatalf("wrong branch availability for %s: %+v", job, rows)
		}
	}
	checkPlacementEdit(t, state, job)
}

func TestPlacementResumesEveryFolderWrite(t *testing.T) {
	steps := []string{"record", "mkdir", "failed marker", "marker stage", "marker", "exclusions", "reservation", "branch base"}
	for name := range exclusionFiles() {
		steps = append(steps, name)
	}
	for _, step := range steps {
		t.Run(step, func(t *testing.T) {
			state := t.TempDir()
			path := filepath.Join(t.TempDir(), enginepaths.WorkerPlacementDirName(os.Getuid(), state))
			folder := Folder{ID: "existing", Path: path, VolumeRoot: filepath.Dir(path), Kind: KindVolumeRoot}
			registry := Registry{FormatVersion: registryFormat, Folders: []Folder{folder}}
			testutil.FailErr(t, "record folder", save(state, registry))
			if step != "record" {
				testutil.FailErr(t, "create folder", os.Mkdir(path, 0o700))
			}
			marked := step != "record" && step != "mkdir" && step != "marker stage" && step != "failed marker"
			if marked {
				testutil.FailErr(t, "write marker", writeMarker(openTestFolder(t, path), folder.ID, state))
			}
			switch step {
			case "record", "mkdir", "marker":
			case "failed marker":
				root := openTestFolder(t, path)
				testutil.FailErr(t, "disconnect before writing marker", os.Rename(path, path+".away"))
				if err := writeMarker(root, folder.ID, state); err == nil {
					t.Fatal("marker published after losing its directory")
				}
				testutil.FailErr(t, "return after failed marker", os.Rename(path+".away", path))
			case "reservation", "branch base", "exclusions":
				testutil.FailErr(t, "write exclusions", writeExclusions(openTestFolder(t, path)))
				if step != "exclusions" {
					registry.Branches = map[string]string{BranchKey("k", "j"): folder.ID}
					testutil.FailErr(t, "save registry", save(state, registry))
				}
				if step == "branch base" {
					testutil.FailErr(t, "make branch base", os.Mkdir(folder.BranchesRoot(), 0o700))
				}
			default:
				target := step
				if step == "marker stage" {
					target = markerFileName
				}
				tmp := filepath.Join(path, "."+target+".0123456789abcdef01234567.tmp")
				testutil.FailErr(t, "interrupt write", os.WriteFile(tmp, []byte("partial"), 0o600))
			}
			req := testRequest(state, "j")
			req.Probe = func(_ context.Context, base string) (bool, error) {
				return base == folder.BranchesRoot(), nil
			}
			decision, err := atVolumeRoot(t.Context(), req, req.StateBranches, Volume{Root: folder.VolumeRoot})
			testutil.FailErr(t, "resume", err)
			if !decision.Clonable || decision.Folder == nil || !Reachable(*decision.Folder) || (decision.Folder.ID == folder.ID) != marked {
				t.Fatalf("resumed placement with marker=%v: %+v", marked, decision.Folder)
			}
			savePlacementEdit(t, *decision.Folder, "j")
			checkPlacementEdit(t, state, "j")
			job := filepath.Join(decision.Base, "k", "j")
			testutil.FailErr(t, "finish edit", os.Remove(filepath.Join(job, "edit")))
			testutil.FailErr(t, "remove finished workspace", os.Remove(job))
			testutil.FailErr(t, "release", ForgetBranch(t.Context(), state, "k", "j"))
			if _, err := os.Lstat(path); !os.IsNotExist(err) {
				t.Fatalf("folder remained after last release: %v", err)
			}
		})
	}
}

func TestPlacementStagingRecoveryLeavesOtherEntriesAlone(t *testing.T) {
	for _, other := range []string{".notes.0123456789abcdef01234567.tmp", ".placement.json.bad.tmp", ".placement.json.0123456789abcdefghijabcd.tmp"} {
		t.Run(other, func(t *testing.T) {
			state := t.TempDir()
			path := filepath.Join(t.TempDir(), enginepaths.WorkerPlacementDirName(os.Getuid(), state))
			testutil.FailErr(t, "create folder", os.Mkdir(path, 0o700))
			folder := Folder{ID: "pending", Path: path, VolumeRoot: filepath.Dir(path), Kind: KindVolumeRoot}
			testutil.FailErr(t, "record pending folder", save(state, Registry{FormatVersion: registryFormat, Folders: []Folder{folder}}))
			staged := "." + markerFileName + ".0123456789abcdef01234567.tmp"
			for _, name := range []string{staged, other} {
				testutil.FailErr(t, "seed entry", os.WriteFile(filepath.Join(path, name), []byte(name), 0o600))
			}
			if _, err := reserve(t.Context(), testRequest(state, "j"), path, KindVolumeRoot); err == nil {
				t.Fatal("claimed a folder with unknown files")
			}
			for _, name := range []string{staged, other} {
				data, err := os.ReadFile(filepath.Join(path, name))
				if err != nil || string(data) != name {
					t.Fatalf("changed %s before proving ownership: got %q err=%v", name, data, err)
				}
			}
			if _, err := os.Lstat(filepath.Join(path, markerFileName)); !os.IsNotExist(err) {
				t.Fatalf("marker in untrusted folder: %v", err)
			}
		})
	}
}

func TestPlacementSizeUsesTheOpenedDisk(t *testing.T) {
	state := t.TempDir()
	first := placedFolder(t, state, "first")
	savePlacementEdit(t, first, "first")
	testutil.FailErr(t, "disconnect first", os.Rename(first.Path, first.Path+".first"))
	second, err := reserve(t.Context(), testRequest(state, "second"), first.Path, KindVolumeRoot)
	testutil.FailErr(t, "reserve second", err)
	savePlacementEdit(t, *second.Folder, "second")
	savePlacementEdit(t, *second.Folder, "first")
	otherMeta := filepath.Join(second.Base, "k", "first"+enginepaths.JobMetaDirSuffix)
	testutil.FailErr(t, "unrelated metadata", os.Mkdir(otherMeta, 0o700))
	testutil.FailErr(t, "write unrelated file", os.WriteFile(filepath.Join(otherMeta, "foreign"), []byte("not ours"), 0o600))

	volumes, err := OpenVolumes(state)
	testutil.FailErr(t, "open second disk", err)
	defer volumes.Close()
	testutil.FailErr(t, "disconnect second", os.Rename(first.Path, first.Path+".second"))
	testutil.FailErr(t, "return first", os.Rename(first.Path+".first", first.Path))
	size, err := volumes.StoredBytes(t.Context())
	if err != nil || size != int64(len("second")) {
		t.Fatalf("wrong folder size: %d err=%v", size, err)
	}
	rows := volumes.PlacedBranches()
	if len(rows) != 2 || rows[0].Available || !rows[1].Available {
		t.Fatalf("wrong availability after swap: %+v", rows)
	}
	for _, row := range rows {
		want := int64(0)
		if row.JobID == "second" {
			want = int64(len("second"))
		}
		size, err := volumes.TreeBytes(t.Context(), row)
		if err != nil || size != want {
			t.Fatalf("size of %s: %d, want %d err=%v", row.JobID, size, want, err)
		}
	}
}

func TestPlacementLeavesAnUnclaimedJobDirectory(t *testing.T) {
	state := t.TempDir()
	folder := placedFolder(t, state, "finished")
	path := filepath.Join(folder.BranchesRoot(), "k", "unclaimed")
	testutil.FailErr(t, "create unclaimed job directory", os.MkdirAll(path, 0o700))
	before, err := os.Lstat(path)
	testutil.FailErr(t, "identify unclaimed directory", err)
	if err := ForgetBranch(t.Context(), state, "k", "finished"); err == nil {
		t.Fatal("unexpected job directory was not reported")
	}
	current, err := os.Lstat(path)
	if err != nil || !os.SameFile(before, current) {
		t.Fatalf("lost unclaimed directory: %v", err)
	}
	registry, err := Load(state)
	testutil.FailErr(t, "reload placements", err)
	if len(registry.Branches) != 0 || len(registry.Folders) != 1 || registry.Folders[0].ID != folder.ID || !Reachable(registry.Folders[0]) {
		t.Fatalf("lost folder identity or retained a finished job: %+v", registry)
	}
}

func TestPlacementRefusesUnrecordedPrivateDirectory(t *testing.T) {
	for _, staged := range []bool{false, true} {
		state := t.TempDir()
		volume := Volume{Root: t.TempDir()}
		path := filepath.Join(volume.Root, enginepaths.WorkerPlacementDirName(os.Getuid(), state))
		testutil.FailErr(t, "plant private directory", os.Mkdir(path, 0o700))
		tmp := filepath.Join(path, "."+markerFileName+".0123456789abcdef01234567.tmp")
		if staged {
			testutil.FailErr(t, "plant staging file", os.WriteFile(tmp, []byte("not ours"), 0o600))
		}
		before, err := os.Lstat(path)
		testutil.FailErr(t, "identify private directory", err)
		req := testRequest(state, "worker")
		req.Probe = func(context.Context, string) (bool, error) { return true, nil }
		decision, err := atVolumeRoot(t.Context(), req, req.StateBranches, volume)
		testutil.FailErr(t, "choose another location", err)
		if decision.Base != req.StateBranches || decision.Clonable || decision.Reason != api.WorkspacePlacementFolderUnrecognized {
			t.Errorf("private directory staged=%t: %+v", staged, decision)
		}
		if _, err := reserve(t.Context(), testRequest(state, "next"), path, KindOutsideRoots); !errors.Is(err, ErrFolderUnrecognized) || unwritable(err) {
			t.Errorf("outside-root refusal staged=%t: %v", staged, err)
		}
		if _, err := reserveOutsideRoots(t.Context(), req, api.WorkspaceVolumeCannotClone, []string{path}); !errors.Is(err, ErrFolderUnrecognized) || !errors.Is(err, ErrNoLocationOutsideRoots) {
			t.Errorf("lost refusal after exhausting candidates: %v", err)
		}
		if current, err := os.Lstat(path); err != nil || !os.SameFile(before, current) {
			t.Errorf("replaced private directory: %v", err)
		}
		if staged {
			if data, err := os.ReadFile(tmp); err != nil || string(data) != "not ours" {
				t.Errorf("changed foreign staging file: %q err=%v", data, err)
			}
		}
		if _, err := os.Lstat(filepath.Join(path, markerFileName)); !os.IsNotExist(err) {
			t.Errorf("unexpected marker: %v", err)
		}
		if registry, err := Load(state); err != nil || len(registry.Folders) != 0 || len(registry.Branches) != 0 {
			t.Errorf("adopted a foreign directory: %+v err=%v", registry, err)
		}
		other := filepath.Join(t.TempDir(), filepath.Base(path))
		fallback, err := reserveOutsideRoots(t.Context(), req, api.WorkspaceVolumeCannotClone, []string{path, other})
		if err != nil || fallback.Folder == nil || fallback.Folder.Path != other || fallback.Reason != api.WorkspaceVolumeCannotClone {
			t.Fatalf("did not use the next safe candidate: %+v err=%v", fallback, err)
		}
	}
}
