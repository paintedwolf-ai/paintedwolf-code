//go:build darwin || linux

package checkpoint

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestLandingChecksEveryResolvedTargetBeforeWriting(t *testing.T) {
	for _, name := range []string{"project", "child", "alias", "wider", "linked parent", "draft", "ordinary"} {
		t.Run(name, func(t *testing.T) {
			wide := t.TempDir()
			state := filepath.Join(wide, "host")
			t.Setenv(configdir.EnvConfigDir, state)
			project := filepath.Join(state, "projects", "p")
			dir := filepath.Join(project, "tool-output")
			testutil.FailErr(t, "make host folder", os.MkdirAll(dir, 0700))
			testutil.FailErr(t, "link host folder", os.Symlink("host/projects/p", filepath.Join(wide, "alias")))
			root, rel := wide, "tool-output/x"
			switch name {
			case "project":
				root = project
			case "child":
				root, rel = dir, "x"
			case "alias":
				root = filepath.Join(wide, "alias")
			case "linked parent":
				rel = "alias/tool-output/x"
			case "wider":
				rel = "host/projects/p/tool-output/x"
			case "draft":
				root = enginepaths.DraftWorkspaceUnder(state, "p")
			}
			testutil.FailErr(t, "prepare output", os.MkdirAll(filepath.Dir(filepath.Join(root, rel)), 0700))
			txn, err := BeginTransaction(TransactionConfig{Dir: filepath.Join(t.TempDir(), "tx"), ID: "publish"})
			testutil.FailErr(t, "begin", err)
			err = txn.ApplyChanges(t.Context(), map[string]string{"primary": root}, []PlannedChange{writeChange("a", "a"), writeChange(rel, "x")})
			if name == "ordinary" || name == "draft" {
				testutil.FailErr(t, "land", err)
				testutil.FailErr(t, "commit", txn.Commit())
				for path, want := range map[string]string{"a": "a", rel: "x"} {
					got, err := os.ReadFile(filepath.Join(root, path))
					if err != nil || string(got) != want {
						t.Fatalf("landed %s: %q %v", path, got, err)
					}
				}
				return
			}
			if !errors.Is(err, layeredfs.ErrInvalidRoot) {
				t.Fatalf("landing into host data returned %v", err)
			}
			for _, path := range []string{"a", rel} {
				if _, err := os.Lstat(filepath.Join(root, path)); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("%s not absent: %v", path, err)
				}
			}
		})
	}
}
