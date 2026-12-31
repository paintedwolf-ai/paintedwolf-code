package consumer_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/consumer"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestScopedSearchIsCompleteOnlyWhenEverythingWasRead(t *testing.T) {
	t.Parallel()
	if os.Getuid() == 0 {
		t.Skip("root reads every file")
	}
	for name, unreadable := range map[string]string{"complete": "", "file": "closed.txt", "folder": "closed"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			mount := t.TempDir()
			testutil.FailErr(t, "create folder", os.Mkdir(filepath.Join(mount, "closed"), 0o755))
			for _, rel := range []string{"open.txt", "closed.txt", "closed/deep.txt"} {
				testutil.FailErr(t, "write "+rel, os.WriteFile(filepath.Join(mount, rel), []byte("needle\n"), 0o644))
			}
			if unreadable != "" {
				path := filepath.Join(mount, unreadable)
				testutil.FailErr(t, "close "+unreadable, os.Chmod(path, 0))
				t.Cleanup(func() { _ = os.Chmod(path, 0o755) })
			}
			eng, err := consumer.NewEngine(consumer.EngineConfig{
				ViewID:           "view-scoped-" + name,
				Roots:            []layeredfs.RootSpec{{ID: "code", Label: "code", TrunkPath: t.TempDir(), IsPrimary: true}},
				MountedRootPaths: map[string]string{"code": mount},
				BackingDir:       t.TempDir(),
			})
			testutil.FailErr(t, "NewEngine", err)

			res, err := eng.SearchWorkspace(t.Context(), consumer.SearchRequest{Query: "needle", AllowScopedTraversal: true})
			testutil.FailErr(t, "SearchWorkspace", err)
			wantMatches := 3
			if unreadable != "" {
				wantMatches = 2
			}
			if len(res.Matches) != wantMatches || res.IncompleteScope != (unreadable != "") ||
				(res.Coverage == consumer.CoverageComplete) != (unreadable == "") {
				t.Fatalf("matches = %d, incomplete = %v, coverage = %s", len(res.Matches), res.IncompleteScope, res.Coverage)
			}
		})
	}
}
