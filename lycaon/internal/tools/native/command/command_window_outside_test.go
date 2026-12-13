//go:build darwin || linux

package command

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	nativefixture "github.com/lycaon/lycaon/internal/tools/native/internal/testfixture"
)

func TestCommandWindowOutsideSettlementOnPromotedExitRetriesAndRestart(t *testing.T) {
	ctx := t.Context()
	home, err := os.UserHomeDir()
	testutil.FailErr(t, "find home directory", err)
	if hostHome := os.Getenv("PW_TEST_HOST_HOME"); hostHome != "" {
		home = hostHome
	}
	base, err := os.MkdirTemp(home, "painted-wolf-ofx03-") //nolint:usetesting // Outside history excludes fixture scratch roots.
	testutil.FailErr(t, "create outside fixture", err)
	t.Cleanup(func() { testutil.FailErr(t, "remove outside fixture", os.RemoveAll(base)) })
	base, err = filepath.EvalSymlinks(base)
	testutil.FailErr(t, "canonicalize fixture", err)

	inside := filepath.Join(base, "project")
	outside := filepath.Join(base, "external")
	for _, dir := range []string{inside, outside} {
		testutil.FailErr(t, "create fixture folder", os.Mkdir(dir, 0o700))
	}

	dbPath := filepath.Join(t.TempDir(), "store.db")
	blobDir := t.TempDir()
	sqlDB := testdbfixture.OpenPath(t, dbPath)
	testdbseed.InsertProject(t, sqlDB, "p1")
	_, err = sqlDB.ExecContext(ctx, `
		INSERT INTO project_roots (id, project_id, path, label, is_primary, added_at)
		VALUES ('r1', 'p1', ?, 'root', 1, ?)
	`, inside, timelayout.Format(time.Now().UTC()))
	testutil.FailErr(t, "insert root", err)
	testdbseed.InsertSession(t, sqlDB, "chat-1", "p1")
	testdbseed.InsertSession(t, sqlDB, "chat-2", "p1")

	outsideID, err := db.New(sqlDB).GetProjectOutsideRootID(ctx, "p1")
	testutil.FailErr(t, "read outside root id", err)
	st := sourceledger.New(sqlDB, blobDir, sourceledger.Timing{})

	tc := nativefixture.Context(inside)
	tc.Identity.ProjectID, tc.Identity.SessionID, tc.Identity.UserTurn, tc.Identity.ToolCallID = "p1", "chat-1", 1, "call-bg"
	tc.Source.OutsideRoot = projectroot.OutsideRef(outsideID)
	tc.Source.Commands = st.Commands
	tc.Files.GrantedWriteRoots = []string{fspath.CanonicalPath(outside)}

	reg := bgprocess.NewRegistry(bgprocess.Config{MaxBackground: 4}, bgprocess.Hooks{})
	reg.Output.SetCaptureProjector(captureprojection.New(&secretmatch.Matcher{}, nil))
	t.Cleanup(func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := reg.Lifecycle.Close(closeCtx); err != nil {
			t.Errorf("close background registry: %v", err)
		}
	})

	// 1. Open command window and bind closeOnExit to a promoted/background process.
	window := openCommandWindow(ctx, tc, "command", "background build")
	if window.open == nil {
		t.Fatal("command window did not open")
	}
	handle, err := reg.StartPipeline(ctx, bgprocess.PipelineSpec{
		SessionID: "chat-1", ProjectID: "p1", Runner: hostcmd.NewRunner(), Mode: bgprocess.JobModeBackground,
		Request: hostcmd.Request{
			Launch:     exec.HostLaunch("ofx03 background command"),
			ProjectDir: inside,
			Stages:     []exec.Stage{{Name: "sleep", Args: []string{"30"}}},
		},
	})
	testutil.FailErr(t, "start background process", err)
	window.closeOnExit(ctx, reg, "chat-1", handle)

	// Write an outside file while the background process is still running.
	firstFile := filepath.Join(outside, "bg-output.txt")
	testutil.FailErr(t, "write outside background output", os.WriteFile(firstFile, []byte("from bg\n"), 0o600))
	beforeLocs, err := st.ChatLocations(ctx, "chat-1")
	testutil.FailErr(t, "check locations before exit", err)
	if len(beforeLocs) != 0 {
		t.Fatalf("locations appeared before promoted process exited: %+v", beforeLocs)
	}

	_, err = reg.Lifecycle.Stop("chat-1", handle, bgprocess.TerminationStoppedByAgent)
	testutil.FailErr(t, "stop background process", err)

	var locs []sourceledger.ChatLocation
	testutil.WaitFor(t, "command window settles outside location after exit", func() bool {
		var listErr error
		locs, listErr = st.ChatLocations(ctx, "chat-1")
		return listErr == nil && len(locs) == 1
	})
	if !locs[0].Available() {
		t.Fatalf("settled location unavailable: %+v", locs[0])
	}

	// 2. Retry / subsequent command write in the same outside folder must not duplicate locations.
	tc.Identity.ToolCallID = "call-retry"
	retryWindow := openCommandWindow(ctx, tc, "command", "retry build")
	if retryWindow.open == nil {
		t.Fatal("retry command window did not open")
	}
	testutil.FailErr(t, "write retry outside file", os.WriteFile(filepath.Join(outside, "retry-output.txt"), []byte("retry\n"), 0o600))
	retryWindow.closeNow(ctx)
	testutil.WaitFor(t, "retry command window settles", func() bool {
		var count int
		return sqlDB.QueryRowContext(ctx, `SELECT count(*) FROM source_chat_files WHERE session_id = 'chat-1'`).Scan(&count) == nil && count == 2
	})

	afterRetry, err := st.ChatLocations(ctx, "chat-1")
	testutil.FailErr(t, "list chat-1 locations after retry", err)
	if len(afterRetry) != 1 || afterRetry[0].ID != locs[0].ID {
		t.Fatalf("retry duplicated or replaced location: %+v, want %+v", afterRetry, locs[0])
	}
	otherLocs, err := st.ChatLocations(ctx, "chat-2")
	testutil.FailErr(t, "list independent chat-2 locations", err)
	if len(otherLocs) != 0 {
		t.Fatalf("independent chat-2 saw locations: %+v", otherLocs)
	}

	// 3. Restart/reopen preserves settled source_chat_files and ChatLocations without manual open.
	reopenedDB := testdbfixture.OpenPath(t, dbPath)
	reopenedStore := sourceledger.New(reopenedDB, blobDir, sourceledger.Timing{})
	persisted, err := reopenedStore.ChatLocations(ctx, "chat-1")
	testutil.FailErr(t, "list persisted locations after restart", err)
	if len(persisted) != 1 || persisted[0].ID != locs[0].ID || !persisted[0].Available() {
		t.Fatalf("persisted locations = %+v, want %+v available", persisted, locs[0])
	}
	var persistedFiles int
	testutil.FailErr(t, "count persisted source_chat_files", reopenedDB.QueryRowContext(ctx, `SELECT count(*) FROM source_chat_files WHERE session_id = 'chat-1'`).Scan(&persistedFiles))
	if persistedFiles != 2 {
		t.Fatalf("persisted source_chat_files = %d, want 2", persistedFiles)
	}
}
