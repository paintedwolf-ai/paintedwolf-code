package portablepython_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestSharedTempRejectsSymlinkAndReadOnlyParentCannotWriteSharedTemp(t *testing.T) {
	t.Parallel()
	svc := newRealPortablePythonService(t)
	ctx := context.Background()

	t.Run("preexisting .tmp symlink fails closed", func(t *testing.T) {
		base := t.TempDir()
		scratchDir := filepath.Join(base, "scratch")
		outsideDir := filepath.Join(base, "outside")
		testutil.FailErr(t, "mkdir scratch", os.MkdirAll(scratchDir, 0o700))
		testutil.FailErr(t, "mkdir outside", os.MkdirAll(outsideDir, 0o700))
		testutil.FailErr(t, "symlink .tmp", os.Symlink(outsideDir, filepath.Join(scratchDir, ".tmp")))

		_, err := svc.ExecuteTool(ctx, portablepython.ToolRequest{
			ExecutionID:     "exec-shared-tmp-symlink",
			SessionID:       "sess-shared-tmp",
			Actor:           "agent:coder",
			View:            "workspace",
			Mode:            pythonruntime.ModeCode,
			Code:            "print('should-not-run')",
			AllowSharedTemp: true,
			SharedTempDir:   filepath.ToSlash(filepath.Join(scratchDir, ".tmp")),
		})
		if err == nil {
			t.Fatal("expected preexisting .tmp symlink to fail closed")
		}
	})

	t.Run("read-only invocation cannot write shared temp through enclosing parent", func(t *testing.T) {
		base := t.TempDir()
		scratchDir := filepath.Join(base, "scratch")
		sharedTmp := filepath.Join(scratchDir, ".tmp")
		testutil.FailErr(t, "mkdir shared tmp", os.MkdirAll(sharedTmp, 0o700))

		resp, err := svc.ExecuteTool(ctx, portablepython.ToolRequest{
			ExecutionID:     "exec-ro-shared-tmp",
			SessionID:       "sess-ro-shared-tmp",
			Actor:           "agent:coder",
			View:            "workspace",
			Mode:            pythonruntime.ModeCode,
			ReadOnly:        true,
			AllowSharedTemp: true,
			SharedTempDir:   filepath.ToSlash(sharedTmp),
			Roots: []pythondocuments.HostRootConfig{{
				ID:       "scratch",
				Dir:      scratchDir,
				ReadOnly: true,
			}},
			RootSpecs: []pythondocuments.RootSpec{{
				ID:        "scratch",
				Label:     "scratch",
				GuestPath: filepath.ToSlash(scratchDir),
				Default:   true,
				ReadOnly:  true,
			}},
			CWD: filepath.ToSlash(scratchDir),
			Code: `import os
try:
    open(os.path.join(os.getcwd(), ".tmp", "leak.txt"), "w").write("nope")
    print("UNEXPECTED_WRITE")
except OSError as e:
    print("DENIED:" + str(e.errno))`,
		})
		testutil.FailErr(t, "execute read-only shared temp check", err)
		stoppedByPolicy := !resp.CleanCompletion && resp.Stop != nil && resp.Stop.Code == pythonruntime.StopEffectNotAllowed
		deniedInGuest := resp.CleanCompletion && resp.ExitCode == 0 && strings.Contains(resp.Stdout, "DENIED:")
		if !stoppedByPolicy && !deniedInGuest {
			t.Fatalf("read-only write to .tmp via parent was not denied: %+v", resp)
		}
		if _, err := os.Stat(filepath.Join(sharedTmp, "leak.txt")); !os.IsNotExist(err) {
			t.Fatalf("leak.txt must not exist in shared temp: %v", err)
		}
	})
}
