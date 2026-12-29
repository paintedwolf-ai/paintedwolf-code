package workerplacement

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestUnknownRegistryFormatIsRefusedUnchanged(t *testing.T) {
	state := t.TempDir()
	path := registryPath(state)
	raw := []byte(`{"format_version":99,"folders":[{"id":"x"}]}`)
	testutil.FailErr(t, "write", os.WriteFile(path, raw, 0o600))
	if _, err := Load(state); !errors.Is(err, ErrUnknownRegistryFormat) {
		t.Fatalf("load err = %v", err)
	}
	if _, err := Purge(context.Background(), state); !errors.Is(err, ErrUnknownRegistryFormat) {
		t.Fatalf("purge err = %v", err)
	}
	if _, err := reserve(t.Context(), testRequest(state, "j"), filepath.Join(t.TempDir(), "folder"), KindVolumeRoot); !errors.Is(err, ErrUnknownRegistryFormat) {
		t.Fatalf("record err = %v", err)
	}
	after, err := os.ReadFile(path)
	testutil.FailErr(t, "read", err)
	if string(after) != string(raw) {
		t.Fatalf("registry changed: %s", after)
	}
}

func testRequest(state, job string) Request {
	return Request{StateRoot: state, StateBranches: enginepaths.WorkerBranchesRootUnder(state), ProjectKey: "k", JobID: job}
}

func placedFolder(t *testing.T, state, job string) Folder {
	t.Helper()
	path := filepath.Join(t.TempDir(), enginepaths.WorkerPlacementDirName(os.Getuid(), state))
	placement, err := reserve(t.Context(), testRequest(state, job), path, KindVolumeRoot)
	testutil.FailErr(t, "reserve", err)
	return *placement.Folder
}

func TestRecordAndResolveAcrossLogicalAndPhysical(t *testing.T) {
	state := t.TempDir()
	folder := placedFolder(t, state, "j")

	root, placed, err := PhysicalBranchRoot(state, "k", "j")
	testutil.FailErr(t, "physical", err)
	if !placed || root != filepath.Join(folder.BranchesRoot(), "k", "j") {
		t.Fatalf("root = %s, placed = %v", root, placed)
	}
	logical, ok, err := LogicalFromPhysical(state, root)
	testutil.FailErr(t, "logical", err)
	if !ok || logical != "worker-branches/k/j" {
		t.Fatalf("logical = %s, %v", logical, ok)
	}
	if _, ok, err := LogicalFromPhysical(state, filepath.Join(t.TempDir(), "worker-branches", "k", "j")); err != nil || ok {
		t.Fatalf("unregistered path resolved: %v, %v", ok, err)
	}
	unrecorded, err := PhysicalFromLogical(state, "worker-branches/abc/other")
	testutil.FailErr(t, "unrecorded", err)
	if unrecorded != filepath.Join(state, "worker-branches", "abc", "other") {
		t.Fatalf("unrecorded = %s", unrecorded)
	}
}

func TestLastForgottenBranchRemovesTheFolder(t *testing.T) {
	state := t.TempDir()
	folder := placedFolder(t, state, "j")
	ctx := context.Background()
	_, err := reserve(ctx, testRequest(state, "b"), folder.Path, KindVolumeRoot)
	testutil.FailErr(t, "reserve second branch", err)
	testutil.FailErr(t, "forget a", ForgetBranch(ctx, state, "k", "j"))
	if !Reachable(folder) {
		t.Fatal("folder removed while a branch remains")
	}
	testutil.FailErr(t, "forget b", ForgetBranch(ctx, state, "k", "b"))
	if _, err := os.Lstat(folder.Path); !os.IsNotExist(err) {
		t.Fatalf("empty folder remains: %v", err)
	}
	if _, err := os.Lstat(registryPath(state)); !os.IsNotExist(err) {
		t.Fatalf("empty registry remains: %v", err)
	}
}

func TestPurgeLeavesAFolderItCannotReachRecorded(t *testing.T) {
	state := t.TempDir()
	reachable := placedFolder(t, state, "j")
	absent := placedFolder(t, state, "other")
	testutil.FailErr(t, "hide", os.Rename(absent.Path, absent.Path+"-away"))
	ctx := context.Background()
	report, err := Purge(ctx, state)
	testutil.FailErr(t, "purge", err)
	if len(report.Removed) != 1 || report.Removed[0] != reachable.Path {
		t.Fatalf("removed = %v", report.Removed)
	}
	if len(report.Unavailable) != 1 || report.Unavailable[0] != absent.Path {
		t.Fatalf("unavailable = %v", report.Unavailable)
	}
	registry, err := Load(state)
	testutil.FailErr(t, "load", err)
	if len(registry.Folders) != 1 || registry.Folders[0].ID != absent.ID {
		t.Fatalf("registry = %+v", registry)
	}
}

func TestPurgeRefusesAFolderWhoseMarkerDoesNotMatch(t *testing.T) {
	state := t.TempDir()
	folder := placedFolder(t, state, "j")
	testutil.FailErr(t, "foreign marker", writeMarker(openTestFolder(t, folder.Path), "someone-else", state))
	report, err := Purge(context.Background(), state)
	testutil.FailErr(t, "purge", err)
	if len(report.Removed) != 0 || len(report.Unavailable) != 1 {
		t.Fatalf("report = %+v", report)
	}
	if _, err := os.Lstat(folder.Path); err != nil {
		t.Fatalf("folder removed: %v", err)
	}
}

func TestFolderFoundAtANewMountPointKeepsItsIdentity(t *testing.T) {
	state := t.TempDir()
	folder := placedFolder(t, state, "j")
	ctx := context.Background()
	moved := filepath.Join(t.TempDir(), filepath.Base(folder.Path))
	testutil.FailErr(t, "move", os.Rename(folder.Path, moved))
	again, err := reserve(ctx, testRequest(state, "j"), moved, KindVolumeRoot)
	testutil.FailErr(t, "reserve", err)
	if again.Folder.ID != folder.ID {
		t.Fatalf("again = %+v", again)
	}
	root, placed, err := PhysicalBranchRoot(state, "k", "j")
	testutil.FailErr(t, "physical", err)
	if !placed || !strings.HasPrefix(root, moved) {
		t.Fatalf("root = %s, placed = %v", root, placed)
	}
}

func TestAnotherInstallationsFolderIsNotAdopted(t *testing.T) {
	first, second := t.TempDir(), t.TempDir()
	folder := placedFolder(t, first, "j")
	if _, err := reserve(t.Context(), testRequest(second, "job"), folder.Path, KindVolumeRoot); err == nil {
		t.Fatal("reserved another installation's folder")
	}
}

func TestAFolderWithAnUnreadableMarkerIsNotTakenOver(t *testing.T) {
	state := t.TempDir()
	path := filepath.Join(t.TempDir(), enginepaths.WorkerPlacementDirName(os.Getuid(), state))
	testutil.FailErr(t, "mkdir", os.Mkdir(path, 0o700))
	marker := filepath.Join(path, markerFileName)
	testutil.FailErr(t, "write marker", os.WriteFile(marker, []byte(`{"format_version":99}`), 0o600))
	if _, err := reserve(t.Context(), testRequest(state, "job"), path, KindVolumeRoot); !errors.Is(err, ErrFolderUnrecognized) || !errors.Is(err, ErrUnknownRegistryFormat) || unwritable(err) {
		t.Fatalf("reserve err = %v", err)
	}
	req := testRequest(state, "job")
	decision, err := atVolumeRoot(t.Context(), req, req.StateBranches, Volume{Root: filepath.Dir(path)})
	if err != nil || decision.Reason != api.WorkspacePlacementFolderUnrecognized || decision.Base != req.StateBranches {
		t.Fatalf("wrong fallback for unreadable marker: %+v err=%v", decision, err)
	}
	raw, err := os.ReadFile(marker)
	testutil.FailErr(t, "read marker", err)
	if string(raw) != `{"format_version":99}` {
		t.Fatalf("marker changed: %s", raw)
	}
}

func TestAssertOutsideRoots(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "root")
	testutil.FailErr(t, "mkdir", os.MkdirAll(root, 0o700))
	for _, path := range []string{root, filepath.Join(root, "a", "b")} {
		if err := AssertOutsideRoots(path, []string{root}); !errors.Is(err, ErrInsideAttachedRoot) {
			t.Fatalf("%s: %v", path, err)
		}
	}
	for _, path := range []string{base, root + "-other", filepath.Join(base, "other")} {
		testutil.FailErr(t, path, AssertOutsideRoots(path, []string{root}))
	}
}

func TestNoLocationOutsideRootsIsTyped(t *testing.T) {
	state := t.TempDir()
	_, err := Decide(context.Background(), Request{
		StateRoot:     state,
		StateBranches: filepath.Join(state, "worker-branches"),
		AttachedRoots: []string{string(filepath.Separator)},
		SourceRoots:   []string{string(filepath.Separator)},
		Probe:         func(context.Context, string) (bool, error) { return false, nil },
	})
	if !errors.Is(err, ErrNoLocationOutsideRoots) {
		t.Fatalf("err = %v", err)
	}
}

func TestPlacementCannotOverruleAnUnreadableRestoredTree(t *testing.T) {
	state := t.TempDir()
	placedFolder(t, state, "job")
	base := enginepaths.WorkerBranchesRootUnder(state)
	testutil.FailErr(t, "create base", os.MkdirAll(base, 0o700))
	key := filepath.Join(base, "k")
	testutil.FailErr(t, "block lookup", os.WriteFile(key, []byte("busy"), 0o600))
	if root, placed, err := PhysicalBranchRoot(state, "k", "job"); err == nil || root != "" || placed {
		t.Fatalf("unreadable state resolved to %q, placed=%v, err=%v", root, placed, err)
	}
	testutil.FailErr(t, "clear obstruction", os.Remove(key))
	restored := filepath.Join(key, "job")
	testutil.FailErr(t, "restore", os.MkdirAll(restored, 0o700))
	if root, placed, err := PhysicalBranchRoot(state, "k", "job"); err != nil || root != restored || placed {
		t.Fatalf("restored tree resolved to %q, placed=%v, err=%v", root, placed, err)
	}
}

func openTestFolder(t *testing.T, path string) *os.Root {
	t.Helper()
	root, err := os.OpenRoot(path)
	testutil.FailErr(t, "open fixture", err)
	t.Cleanup(func() { _ = root.Close() })
	return root
}
