package native

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

func TestRemovalKeepsTreeReplacedAfterInspection(t *testing.T) {
	for _, operation := range []string{"move", "delete"} {
		t.Run(operation, func(t *testing.T) {
			f := newBranchScopeFixture(t)
			tc := f.workerContext()
			ctx, memory := t.Context(), programDoorMemory(t)
			dst := filepath.Join(f.dir, "selected")
			src := filepath.Join(f.dir, "source")
			testutil.FailErr(t, "seed source", os.Mkdir(src, 0700))
			testutil.FailErr(t, "seed destination", os.Mkdir(dst, 0700))
			testutil.FailErr(t, "seed selected child", os.WriteFile(filepath.Join(dst, "old"), []byte("old"), 0600))
			resolved := projectpaths.Resolved{Root: projectroot.RootRef{Path: f.dir, IsPrimary: true}, ScopeRel: "selected", Abs: dst}
			summary, err := inspectDeleteTree(ctx, nil, tc, resolved, "", memory, true)
			testutil.FailErr(t, "inspect selected tree", err)
			if summary.bytes != 3 {
				t.Fatalf("inspected %d bytes", summary.bytes)
			}
			testutil.FailErr(t, "move inspected tree aside", os.Rename(dst, dst+".saved"))
			testutil.FailErr(t, "install replacement folder", os.Mkdir(dst, 0700))
			testutil.FailErr(t, "install replacement child", os.WriteFile(filepath.Join(dst, "new"), []byte("replacement"), 0600))
			if operation == "move" {
				err = renameAgentEntry(ctx, tc, testMutationTarget(src), testMutationTarget(dst), summary, memory)
			} else {
				err = removeAgentTree(ctx, tc, testMutationTarget(dst), "selected", summary, memory)
			}
			if err == nil {
				t.Error("accepted replacement tree")
			}
			got, readErr := os.ReadFile(filepath.Join(dst, "new"))
			testutil.FailErr(t, "read replacement child", readErr)
			if string(got) != "replacement" {
				t.Fatalf("replacement changed to %q", got)
			}
			if _, err := os.Stat(src); err != nil {
				t.Fatalf("source moved: %v", err)
			}
		})
	}
}

func inspectedTree(t *testing.T, path string) deleteTreeSummary {
	t.Helper()
	id, err := selectedFolder(path)
	testutil.FailErr(t, "identify inspected folder", err)
	return deleteTreeSummary{identity: id}
}

func TestRecaptureKeepsDirectoryInPlaceOfSelectedFile(t *testing.T) {
	f := newBranchScopeFixture(t)
	target := testMutationTarget(filepath.Join(f.dir, "selected"))
	testutil.FailErr(t, "seed selected file", os.WriteFile(target.Abs, []byte("a"), 0600))
	var err error
	target.selected, err = os.Lstat(target.Abs)
	testutil.FailErr(t, "select file", err)
	testutil.FailErr(t, "set selected file aside", os.Rename(target.Abs, target.Abs+".saved"))
	testutil.FailErr(t, "replace file with folder", os.Mkdir(target.Abs, 0700))
	if err := removeAgentPath(t.Context(), f.workerContext(), target, programDoorMemory(t)); err == nil {
		t.Fatal("removed replacement")
	}
	if info, err := os.Lstat(target.Abs); err != nil || !info.IsDir() {
		t.Fatalf("replacement folder: %v %v", info, err)
	}
}
