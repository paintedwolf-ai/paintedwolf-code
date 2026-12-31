//go:build darwin || linux

package workspace_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/workspace"
)

// A materialized copy keeps full Git stat checks so first status and later
// queries detect equal-size edits even when the original timestamp is restored,
// both when edited in the source before copying and in the worker after copying.
func TestFirstGitStatusOfAMaterializedCopyDetectsTimestampPreservingEdits(t *testing.T) {
	for _, engine := range []string{"system", "bundled"} {
		t.Run(engine, func(t *testing.T) {
			gitStatus := func(dir string) string {
				t.Helper()
				if engine == "bundled" {
					out, code, err := gitexec.Run(t.Context(), dir, []string{"status", "--porcelain"}, gitexec.Opts{})
					if err != nil || code != 0 {
						t.Fatalf("bundled git status failed: exit %d %v\n%s", code, err, out)
					}
					return string(out)
				}
				cmd := exec.CommandContext(t.Context(), "git", "-C", dir, "status", "--porcelain")
				cmd.Env = []string{"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull}
				out, err := cmd.CombinedOutput()
				testutil.FailErr(t, "system git status", err)
				return string(out)
			}

			source := t.TempDir()
			aged := time.Now().Add(-time.Hour).Truncate(time.Second)
			for i := range 40 {
				name := fmt.Sprintf("file-%02d.txt", i)
				path := filepath.Join(source, name)
				testutil.FailErr(t, "seed "+name, os.WriteFile(path, []byte(fmt.Sprintf("body %02d\n", i)), 0o644))
				testutil.FailErr(t, "age "+name, os.Chtimes(path, aged, aged))
			}
			gittest.InitCommit(t, source, "initial")
			if got := gitStatus(source); got != "" {
				t.Fatalf("clean source status = %q, want empty", got)
			}

			state, err := filepath.EvalSymlinks(t.TempDir())
			testutil.FailErr(t, "resolve state", err)
			mgr := workspace.NewManager(enginepaths.WorkerBranchesRootUnder(state), platform.NewSelector(platform.Config{}), workspace.Filesystem{})

			// Clean copy first, then an equal-size edit in the worker with its original mtime restored.
			workerCopy, err := mgr.CreateWorkerWorkspace(context.Background(), source, "job-worker-edit-"+engine)
			testutil.FailErr(t, "create clean branch", err)
			t.Cleanup(func() { _ = mgr.DestroyWorkerWorkspace(context.Background(), workerCopy) })
			if got := gitStatus(workerCopy.Root); got != "" {
				t.Fatalf("clean copy first status = %q, want empty", got)
			}
			workerTarget := filepath.Join(workerCopy.Root, "file-07.txt")
			// Replace atomically so the inode changes even within the same whole second
			// on Git builds without nanosecond stat granularity, while size and mtime match.
			workerTemp := workerTarget + ".tmp"
			testutil.FailErr(t, "write worker temp", os.WriteFile(workerTemp, []byte("edit 07\n"), 0o644))
			testutil.FailErr(t, "restore worker mtime", os.Chtimes(workerTemp, aged, aged))
			testutil.FailErr(t, "replace worker file", os.Rename(workerTemp, workerTarget))
			if got := gitStatus(workerCopy.Root); got != " M file-07.txt\n" {
				t.Fatalf("worker edit status = %q, want %q", got, " M file-07.txt\n")
			}
			workerBytes, err := os.ReadFile(workerTarget)
			testutil.FailErr(t, "read worker file", err)
			if string(workerBytes) != "edit 07\n" {
				t.Fatalf("worker file bytes = %q, want %q", workerBytes, "edit 07\n")
			}
			sourceBytes, err := os.ReadFile(filepath.Join(source, "file-07.txt"))
			testutil.FailErr(t, "read untouched source file", err)
			if string(sourceBytes) != "body 07\n" {
				t.Fatalf("source file bytes = %q, want %q", sourceBytes, "body 07\n")
			}

			// Equal-size edit in the source with its original mtime restored before copying.
			sourceTarget := filepath.Join(source, "file-19.txt")
			testutil.FailErr(t, "edit source file", os.WriteFile(sourceTarget, []byte("edit 19\n"), 0o644))
			testutil.FailErr(t, "restore source mtime", os.Chtimes(sourceTarget, aged, aged))
			sourceCopy, err := mgr.CreateWorkerWorkspace(context.Background(), source, "job-source-edit-"+engine)
			testutil.FailErr(t, "create branch from edited source", err)
			t.Cleanup(func() { _ = mgr.DestroyWorkerWorkspace(context.Background(), sourceCopy) })
			if got := gitStatus(sourceCopy.Root); got != " M file-19.txt\n" {
				t.Fatalf("source edit first status = %q, want %q", got, " M file-19.txt\n")
			}
			copiedBytes, err := os.ReadFile(filepath.Join(sourceCopy.Root, "file-19.txt"))
			testutil.FailErr(t, "read copied edited file", err)
			if string(copiedBytes) != "edit 19\n" {
				t.Fatalf("copied file bytes = %q, want %q", copiedBytes, "edit 19\n")
			}
		})
	}
}
