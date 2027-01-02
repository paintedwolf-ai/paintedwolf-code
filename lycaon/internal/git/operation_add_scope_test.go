package git

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

func TestNamedAddPreparationVisitsDoNotGrowWithUnrelatedTree(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		unrelated int
		tracked   bool
	}{{"empty", 0, false}, {"untracked", 128, false}, {"tracked-empty", 0, true}, {"tracked-full", 128, true}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			visits := namedAddPreparationVisits(t, tc.tracked, tc.unrelated)
			if tc.unrelated > 0 {
				baseline := namedAddPreparationVisits(t, tc.tracked, 0)
				if visits > baseline {
					t.Fatalf("named add work grew from %d to %d visits with %d unrelated files", baseline, visits, tc.unrelated)
				}
			}
		})
	}
}

func namedAddPreparationVisits(t *testing.T, tracked bool, unrelated int) int {
	t.Helper()
	root := t.TempDir()
	var err error
	root, err = filepath.EvalSymlinks(root)
	testutil.FailErr(t, "resolve repository", err)
	gittest.Init(t, root)
	testutil.FailErr(t, "write selected file", os.WriteFile(filepath.Join(root, "README.txt"), []byte("selected\n"), 0o644))
	for i := range unrelated {
		name := filepath.Join(root, fmt.Sprintf("unrelated-%03d.txt", i))
		testutil.FailErr(t, "write unrelated file", os.WriteFile(name, []byte("other\n"), 0o644))
	}
	if tracked {
		gittest.Run(t, root, "add", ".")
		gittest.Run(t, root, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "baseline")
		testutil.FailErr(t, "modify selected file", os.WriteFile(filepath.Join(root, "README.txt"), []byte("changed\n"), 0o644))
	}
	repo, err := gitrepo.Discover(root)
	testutil.FailErr(t, "discover repository", err)
	_, initialStatus, err := readRepositoryStateAndStatus(t.Context(), repo.Root)
	testutil.FailErr(t, "read initial full listing", err)
	initialListingEntries := strings.Count(initialStatus, "\x00")
	wantInitial := 1 + unrelated
	if tracked {
		wantInitial = 1
	}
	if initialListingEntries != wantInitial {
		t.Fatalf("initial full listing entries = %d, want %d (tracked=%v unrelated=%d)", initialListingEntries, wantInitial, tracked, unrelated)
	}
	visitedEntries := 0
	ctx := context.WithValue(t.Context(), operationVisitKey{}, func(count int) { visitedEntries += count })
	prepared, err := prepareLeasedOperation(ctx, repo, OperationRequest{Kind: "add", Paths: []string{"README.txt"}})
	testutil.FailErr(t, "prepare named add", err)
	defer prepared.close()
	wantBefore, wantAfter, maxVisits := "", "selected\n", 3
	if tracked {
		wantBefore, wantAfter, maxVisits = "selected\n", "changed\n", 4
	}
	if !slices.Equal(prepared.result.Paths, []string{"README.txt"}) || len(prepared.files) != 1 {
		t.Fatalf("named add review paths=%v files=%v", prepared.result.Paths, prepared.files)
	}
	review := prepared.files[0]
	if review.Path != "README.txt" || !review.IndexOnly || review.IndexStage != 0 || review.Before.Exists != tracked || !review.After.Exists || string(review.Before.Bytes) != wantBefore || string(review.After.Bytes) != wantAfter {
		t.Fatalf("named add did not review the selected index delta: %+v", review)
	}
	if visitedEntries < 1 || visitedEntries > maxVisits {
		t.Fatalf("named add visited %d preparation entries with %d unrelated files; expected accounted work within 1..%d", visitedEntries, unrelated, maxVisits)
	}
	return visitedEntries
}

func TestAddReviewsChangedSubmoduleDespiteDisplaySettings(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve repository", err)
	gittest.Init(t, root)
	module := filepath.Join(root, "module")
	gittest.Run(t, root, "init", "module")
	gittest.Run(t, module, "commit", "--allow-empty", "-m", "first")
	before := gittest.Run(t, module, "rev-parse", "HEAD")
	gittest.CommitAll(t, root, "record module")
	gittest.Run(t, module, "commit", "--allow-empty", "-m", "second")
	after := gittest.Run(t, module, "rev-parse", "HEAD")
	gittest.Run(t, root, "config", "diff.ignoreSubmodules", "all")
	repo, err := gitrepo.Discover(root)
	testutil.FailErr(t, "discover repository", err)
	for _, req := range []OperationRequest{{Kind: "add", Mode: "all"}, {Kind: "add", Paths: []string{"module"}}} {
		prepared, err := prepareLeasedOperation(t.Context(), repo, req)
		testutil.FailErr(t, "prepare submodule update", err)
		prepared.close()
		if len(prepared.files) != 1 {
			t.Fatalf("add %+v reviewed %+v, want the changed module", req, prepared.files)
		}
		file := prepared.files[0]
		if file.Path != "module" || !file.IndexOnly || string(file.Before.Bytes) != before || string(file.After.Bytes) != after {
			t.Fatalf("reviewed %+v, want module index change from %q to %q", file, before, after)
		}
	}
}

func TestAddUnchangedFileWithDisplaySettings(t *testing.T) {
	for key, value := range map[string]string{"diff.ignoreSubmodules": "all", "status.renames": "false", "diff.renames": "false"} {
		t.Run(key, func(t *testing.T) {
			root, err := filepath.EvalSymlinks(t.TempDir())
			testutil.FailErr(t, "resolve repository", err)
			testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(root, "file"), []byte("unchanged\n"), 0o600))
			gittest.InitCommit(t, root, "initial")
			gittest.Run(t, root, "config", key, value)
			before := gittest.Run(t, root, "write-tree")
			result, err := NewManager().Operate(t.Context(), root, OperationRequest{Kind: "add", Paths: []string{"file"}})
			testutil.FailErr(t, "add unchanged file", err)
			if !result.Status.Succeeded() || len(result.Paths) != 0 || gittest.Run(t, root, "write-tree") != before {
				t.Fatalf("add on a clean tree: %+v", result)
			}
		})
	}
}
