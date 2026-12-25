package worker

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// What an interrupted merge left is reported without a change to it, for the
// record of this build and for the one of the released build. A file that
// cannot be read any more is reported too.
func TestInspectionNamesWhatRecoveryCannotRestore(t *testing.T) {
	for _, record := range []string{"current", "shipped"} {
		for _, state := range []string{"merged", "edited since", "folder gone"} {
			t.Run(record+"/"+state, func(t *testing.T) {
				root, dataDir := filepath.Join(t.TempDir(), "project"), t.TempDir()
				task := &api.WorkerTask{ID: "job-left", WorkspacePath: root, WorkspaceRoot: filepath.Join(t.TempDir(), "branch")}
				testutil.FailErr(t, "create the folder", os.Mkdir(root, 0o755))
				primary := filepath.Join(root, "a.txt")
				testutil.FailErr(t, "seed", os.WriteFile(primary, []byte("old\n"), 0o644))
				testutil.FailErr(t, "set the mode", os.Chmod(primary, 0o644))
				promote := PromoteRootsForTask(task, nil)
				if record == "shipped" {
					path := shippedPromoteJournalPath(dataDir, task.ID)
					testutil.FailErr(t, "create journals", os.MkdirAll(filepath.Dir(path), 0o700))
					testutil.FailErr(t, "write the journal", os.WriteFile(path, fmt.Appendf(nil,
						`{"version":1,"job_id":%q,"mutations":[{"path":"a.txt","original":"b2xkCg==","original_exists":true,"original_mode":420,"target_sha256":%q,"target_exists":true,"target_mode":420}]}`,
						task.ID, contentSHA256([]byte("new\n"))), 0o600))
					testutil.FailErr(t, "merge", os.WriteFile(primary, []byte("new\n"), 0o644))
				} else {
					tx, err := beginPromoteTransaction(dataDir, task.ID, []promoteMutation{{
						path: "a.txt", original: []byte("old\n"), originalExists: true, originalMode: 0o644,
						target: []byte("new\n"), targetExists: true,
					}})
					testutil.FailErr(t, "begin", err)
					testutil.FailErr(t, "merge", tx.apply(t.Context(), promote, task))
				}
				switch state {
				case "edited since":
					testutil.FailErr(t, "edit", os.WriteFile(primary, []byte("mine\n"), 0o644))
				case "folder gone":
					testutil.FailErr(t, "take the folder away", os.Rename(root, root+"-elsewhere"))
				}

				remains := inspectPromoteTransaction(dataDir, task.ID, promote, task)
				if len(remains.Changed) != 1 || !slices.Contains([]string{primary, resolved(t, primary)}, remains.Changed[0]) {
					t.Errorf("changed = %q; want %q", remains.Changed, primary)
				}
				_, err := recoverPromoteTransaction(t.Context(), dataDir, task.ID, promote, task)
				if restores := state == "merged"; (remains.Blocked == nil) != restores || (err == nil) != restores {
					t.Errorf("blocked = %v, recovery = %v; want both to allow it: %v", remains.Blocked, err, restores)
				}
			})
		}
	}
}

func resolved(t *testing.T, path string) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(filepath.Dir(filepath.Dir(path)))
	testutil.FailErr(t, "resolve the folder", err)
	return filepath.Join(dir, filepath.Base(filepath.Dir(path)), filepath.Base(path))
}
