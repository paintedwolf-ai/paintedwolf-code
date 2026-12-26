package gitrelations_test

import (
	"context"
	"io"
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

	t.Run("paired_porcelain_merge_precedence", func(t *testing.T) {
		porcelain := "?? first.txt\x00D  first.txt\x00M  second.txt\x00   second.txt\x00A  third.txt\x00M  third.txt\x00"
		stub := gitrelations.NewReader(gitrelations.Config{
			RootID:  "r-status-merge",
			RootDir: dir,
			RunGit: func(_ context.Context, _ string, _ []string, dst io.Writer) (int, error) {
				_, _ = io.WriteString(dst, porcelain)
				return 0, nil
			},
		})
		rows, gaps, err := stub.Status(t.Context(), recordrelations.Request{})
		testutil.FailErr(t, "stub status", err)
		if len(gaps) != 0 || len(rows) != 3 {
			t.Fatalf("stub status = (%+v, gaps=%+v), want 3 rows with no gaps", rows, gaps)
		}
		want := map[string][2]string{
			"first.txt":  {"D", "?"},
			"second.txt": {"M", ""},
			"third.txt":  {"M", ""},
		}
		for _, row := range rows {
			w, ok := want[row.Path]
			if !ok || row.IndexStatus != w[0] || row.WorktreeStatus != w[1] {
				t.Fatalf("unexpected merged row %+v", row)
			}
		}
	})
}
