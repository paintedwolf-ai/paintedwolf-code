package gitrelations_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/gitrelations"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestStatusJoinsPairedRecordsWithAndWithoutPathFilter(t *testing.T) {
	dir := t.TempDir()
	runGitFixture(t, dir, "init", "-b", "main")
	runGitFixture(t, dir, "config", "user.email", "test@example.com")
	runGitFixture(t, dir, "config", "user.name", "Test")
	testutil.FailErr(t, "write tracked file", os.WriteFile(filepath.Join(dir, "recreated.txt"), []byte("v1\n"), 0o600))
	runGitFixture(t, dir, "add", "recreated.txt")
	runGitFixture(t, dir, "commit", "-m", "add recreated.txt")

	// Stage removal and recreate the file on disk so Git emits "D " and "??"
	// as paired porcelain records for the same path.
	runGitFixture(t, dir, "rm", "recreated.txt")
	testutil.FailErr(t, "recreate file", os.WriteFile(filepath.Join(dir, "recreated.txt"), []byte("v2\n"), 0o600))

	r := gitrelations.NewReader(gitrelations.Config{RootID: "r-status-pair", RootDir: dir})

	for name, req := range map[string]recordrelations.Request{
		"unfiltered":    {},
		"path_filtered": {Equal: map[string]any{"path": "recreated.txt"}},
	} {
		t.Run(name, func(t *testing.T) {
			rows, gaps, err := r.Status(t.Context(), req)
			testutil.FailErr(t, "status "+name, err)
			if len(gaps) != 0 {
				t.Fatalf("%s unexpected gaps: %+v", name, gaps)
			}
			if len(rows) != 1 {
				t.Fatalf("%s rows = %+v, want 1 row", name, rows)
			}
			if rows[0].Path != "recreated.txt" || rows[0].IndexStatus != "D" || rows[0].WorktreeStatus != "?" {
				t.Fatalf("%s row = %+v, want Path=recreated.txt IndexStatus=D WorktreeStatus=?", name, rows[0])
			}
		})
	}
}
