//go:build unix

package git

import (
	"context"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/enginepaths"
	lycaonexec "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

const (
	leftoverRepoEnv = "LYCAON_TEST_LEFTOVER_REPO"
	leftoverText    = "amber-lantern-unsaved"
)

func copiesOf(t *testing.T, text string, roots ...string) []string {
	t.Helper()
	var found []string
	for _, root := range roots {
		_ = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err == nil && entry.Type().IsRegular() {
				if raw, err := os.ReadFile(path); err == nil && strings.Contains(string(raw), text) {
					found = append(found, path)
				}
			}
			return nil
		})
	}
	return found
}

func leftoverRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	testutil.FailErr(t, "seed", os.WriteFile(filepath.Join(dir, "file.txt"), []byte("one\n"), 0o644))
	gittest.InitCommit(t, dir, "one")
	gittest.Run(t, dir, "branch", "-M", "main")
	gittest.Run(t, dir, "branch", "aside")
	testutil.FailErr(t, "add what is not committed", os.WriteFile(filepath.Join(dir, "added.txt"), []byte(leftoverText), 0o600))
	return dir
}

func switchAside(ctx context.Context, dir string, review func() error) error {
	_, err := NewManager().Operate(ctx, dir, OperationRequest{Kind: "checkout", Branch: "aside", Review: func(context.Context, []RestoreFile) error { return review() }})
	return err
}

// A preparation holds the person's own content. Whatever ends the engine in the
// middle of one, no copy of it stays.
func TestACopyLeftByACrashGoes(t *testing.T) {
	t.Run("the engine is killed", func(t *testing.T) {
		dir, state, temp := leftoverRepo(t), t.TempDir(), t.TempDir()
		self, err := os.Executable()
		testutil.FailErr(t, "locate the test binary", err)
		engine := exec.Command(self, "-test.run=^TestLeftoverHelperProcess$")
		engine.Env = append(os.Environ(), leftoverRepoEnv+"="+dir, configdir.EnvConfigDir+"="+state, "TMPDIR="+temp)
		testutil.FailErr(t, "start the engine", engine.Start())
		t.Cleanup(func() { _ = engine.Process.Kill(); _ = engine.Wait() })
		for len(copiesOf(t, leftoverText, state, temp)) == 0 {
			if t.Context().Err() != nil {
				t.Fatal("the preparation made no copy")
			}
			time.Sleep(20 * time.Millisecond)
		}
		testutil.FailErr(t, "kill the engine", engine.Process.Kill())
		_ = engine.Wait()
		for len(copiesOf(t, leftoverText, state, temp)) > 0 {
			if t.Context().Err() != nil {
				t.Fatal("a copy outlived the engine")
			}
			time.Sleep(20 * time.Millisecond)
		}
	})
	t.Run("the computer stops", func(t *testing.T) {
		dir, state := leftoverRepo(t), t.TempDir()
		t.Setenv(configdir.EnvConfigDir, state)
		work := enginepaths.ActionWorkRootUnder(state)
		testutil.FailErr(t, "switch", switchAside(t.Context(), dir, func() error {
			entries, err := os.ReadDir(work)
			for _, entry := range entries {
				// What lies there now is what an earlier boot would have left.
				earlier := filepath.Join(work, enginepaths.ActionWorkPrefix+"00000000-"+entry.Name())
				if err := os.CopyFS(earlier, os.DirFS(filepath.Join(work, entry.Name()))); err != nil {
					return err
				}
			}
			return err
		}))
		if len(copiesOf(t, leftoverText, work)) == 0 {
			t.Fatal("nothing was left, so its removal proves nothing")
		}
		_, err := lycaonexec.RemoveEndedWork()
		testutil.FailErr(t, "start again", err)
		if left := copiesOf(t, leftoverText, state); len(left) > 0 {
			t.Fatalf("after the next start there is still %q", left)
		}
	})
}

// TestLeftoverHelperProcess plays the engine, not a test.
func TestLeftoverHelperProcess(t *testing.T) {
	dir := os.Getenv(leftoverRepoEnv)
	if dir == "" {
		t.Skip("helper process of TestACopyLeftByACrashGoes")
	}
	self, err := os.Executable()
	testutil.FailErr(t, "locate the test binary", err)
	testutil.FailErr(t, "start the companion", lycaonexec.StartReaper(self, lycaonexec.ReaperCommand))
	testutil.FailErr(t, "switch", switchAside(t.Context(), dir, func() error {
		time.Sleep(90 * time.Second)
		return nil
	}))
}
