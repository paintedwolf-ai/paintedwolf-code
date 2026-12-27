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
			summary, err := inspectDeleteTree(ctx, nil, tc, resolved, "", memory, nil, true)
			testutil.FailErr(t, "inspect selected tree", err)
			if summary.bytes != 3 {
				t.Fatalf("inspected %d bytes", summary.bytes)
			}
			testutil.FailErr(t, "move inspected tree aside", os.Rename(dst, dst+".saved"))
			testutil.FailErr(t, "install replacement folder", os.Mkdir(dst, 0700))
			testutil.FailErr(t, "install replacement child", os.WriteFile(filepath.Join(dst, "new"), []byte("replacement"), 0600))
			if operation == "move" {
				err = renameAgentEntry(ctx, tc, testMutationTarget(src), testMutationTarget(dst), summary.bytes, memory, nil)
			} else {
				err = removeAgentTree(ctx, tc, testMutationTarget(dst), "selected", summary.bytes, memory, nil)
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
