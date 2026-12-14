//go:build !windows

package command_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestConfinedForegroundPromotionSurvivesTurnCancelAndRetainsOutput(t *testing.T) {
	tool, reg := newCommandTool(t)
	ctx := commandToolContext(t.TempDir(), "promoted-live", "")
	captured := &tools.ToolInvocationOut{}
	ctx.Effects.Out = captured

	turnCtx, cancelTurn := context.WithCancel(t.Context())
	defer cancelTurn()

	args := map[string]any{
		"command": "printf 'phase-1\\n'; sleep 0.3; printf 'phase-2\\n'; sleep 10",
		"wait_ms": float64(50),
	}
	foreground := command.ConfinedForeground{Background: reg, Runner: tool.Runner, Boundary: tool.Boundary, ToolName: "command"}
	_, outcome, err := foreground.Run(turnCtx, args, ctx)
	testutil.FailErr(t, "run confined foreground command", err)
	if outcome.Finished {
		t.Fatal("foreground command ended before promotion")
	}
	raw, err := command.EncodeCommandRunning(ctx, outcome, command.WaitBudget(args))
	testutil.FailErr(t, "render promoted command", err)
	if captured.Process == nil || !captured.Process.Running || captured.Process.Handle == "" {
		t.Fatalf("expected promoted live process handle, got %+v (raw=%s)", captured.Process, raw)
	}
	handle := captured.Process.Handle
	t.Cleanup(func() {
		_ = reg.Lifecycle.DisposeSession(context.Background(), ctx.Identity.SessionID, bgprocess.TerminationChatDeleted)
	})

	// Turn stop releases awaited processes while promoted work retains its lifetime.
	cancelTurn()
	testutil.FailErr(t, "dispose awaited on turn stop", reg.Lifecycle.DisposeAwaitedSession(t.Context(), ctx.Identity.SessionID, bgprocess.TerminationStoppedByUser))

	if !reg.HasRunning(ctx.Identity.SessionID) {
		t.Fatal("promoted command stopped when turn context was cancelled and awaited processes disposed")
	}
	active := reg.ActiveJobs(ctx.Identity.SessionID)
	if len(active) != 1 || active[0].Handle != handle {
		t.Fatalf("active jobs after turn stop = %+v, want [%s]", active, handle)
	}

	outputTool := &command.CommandOutputTool{Registry: reg}
	deadline := time.Now().Add(5 * time.Second)
	for {
		outRaw, err := outputTool.Run(t.Context(), map[string]any{"handle": handle}, ctx)
		testutil.FailErr(t, "read promoted command output", err)
		if strings.Contains(outRaw, "phase-1") && strings.Contains(outRaw, "phase-2") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("promoted command did not deliver phase-2 output after turn cancel; last=%s", outRaw)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func shSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}

func TestConfinedPromotedCommandSettlesOutsideWriteOnNormalExit(t *testing.T) {
	if !confine.Available() {
		t.Skip("OS confinement unavailable on this host")
	}
	admissiontest.Enable(t)
	t.Setenv("LYCAON_SANDBOX_NETWORK", "deny")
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

	tool, reg := newCommandTool(t)
	t.Cleanup(func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := reg.Lifecycle.Close(closeCtx); err != nil {
			t.Errorf("close background registry: %v", err)
		}
	})

	tc := commandToolContext(inside, "chat-1", "")
	tc.Identity.ProjectID = "p1"
	tc.Identity.UserTurn = 1
	tc.Identity.ToolCallID = "call-promoted"
	tc.Source.Roots = []projectroot.RootRef{{ID: "r1", Path: inside, IsPrimary: true}}
	tc.Source.OutsideRoot = projectroot.OutsideRef(outsideID)
	tc.Source.Commands = st.Commands
	tc.Source.SourceWorkspaceKind = api.SourceWorkspaceKindProject
	tc.Files.GrantedWriteRoots = []string{fspath.CanonicalPath(outside)}
	tc.Files.ApprovedFileAccess = []pathgrant.Path{{Path: fspath.CanonicalPath(outside), Access: pathgrant.AccessWrite}}
	tc.Effects.Out = &tools.ToolInvocationOut{}

	foreground := command.ConfinedForeground{
		Background: reg, Runner: tool.Runner, Boundary: tool.Boundary, ToolName: "command",
	}

	// 1. Run a real confined command that exceeds wait_ms, promotes to background,
	// writes the outside file itself, and exits normally with status 0.
	promotedFile := filepath.Join(outside, "promoted.txt")
	promotedRel, ok := projectroot.OutsideRel(promotedFile)
	if !ok {
		t.Fatalf("%s has no outside-namespace path", promotedFile)
	}
	args := map[string]any{
		"command": fmt.Sprintf("sleep 0.25; printf 'written-by-child\\n' > %s", shSingleQuote(promotedFile)),
		"wait_ms": float64(50),
	}
	res, outcome, err := foreground.Run(ctx, args, tc)
	testutil.FailErr(t, "run confined promoted command", err)
	if res != nil || outcome.Finished || outcome.Handle == "" {
		t.Fatalf("expected actual command promotion, got finished=%v handle=%q res=%+v", outcome.Finished, outcome.Handle, res)
	}
	if !outcome.Boundary.Applied {
		t.Fatalf("expected OS confinement to be applied, got boundary=%+v", outcome.Boundary)
	}
	if outcome.SourceWindow == nil || outcome.SourceWindow.ID == "" || outcome.SourceWindow.Settled {
		t.Fatalf("expected open unsettled command window on promotion, got %+v", outcome.SourceWindow)
	}
	windowID := outcome.SourceWindow.ID
	t.Cleanup(func() {
		_ = reg.Lifecycle.DisposeSession(context.Background(), tc.Identity.SessionID, bgprocess.TerminationChatDeleted)
	})

	// Wait for the promoted child process to finish normally (exit 0).
	testutil.WaitFor(t, "promoted confined child exits normally with status 0", func() bool {
		out, readErr := reg.Output.ReadOutput(ctx, "chat-1", outcome.Handle)
		if readErr != nil || out.Running || out.ExitCode == nil {
			return false
		}
		if *out.ExitCode != 0 {
			t.Fatalf("promoted child exited with status %d, want 0", *out.ExitCode)
		}
		return true
	})

	gotBytes, err := os.ReadFile(promotedFile)
	testutil.FailErr(t, "read file written by promoted child", err)
	if string(gotBytes) != "written-by-child\n" {
		t.Fatalf("promoted file content = %q, want %q", string(gotBytes), "written-by-child\n")
	}

	// Wait for automatic command-window settlement without any manual open.
	var locs []sourceledger.ChatLocation
	testutil.WaitFor(t, "command window settles outside location after normal exit", func() bool {
		var listErr error
		locs, listErr = st.ChatLocations(ctx, "chat-1")
		return listErr == nil && len(locs) == 1
	})
	if locs[0].SessionID != "chat-1" || locs[0].AnchorIdentity == "" || !locs[0].Available() {
		t.Fatalf("settled location = %+v, want owner chat-1 with valid anchor identity and Available=true", locs[0])
	}
	originalLoc := locs[0]
	assertAttributedOutsideEffect(t, ctx, st, outsideID, windowID, promotedRel)
	assertChatFileIsolation(t, ctx, sqlDB, st)
	assertRetryAndRestartPersistence(t, ctx, foreground, tc, sqlDB, st, outside, dbPath, blobDir, originalLoc)
}

func assertAttributedOutsideEffect(
	t *testing.T, ctx context.Context, st *sourceledger.Store, outsideID, windowID, promotedRel string,
) {
	t.Helper()
	walk, err := st.Walk.QueryWalk(
		ctx, "p1", sourceledger.Baseline{Kind: sourceledger.BaselineSession, SessionID: "chat-1"},
		100, 0, sourceledger.CommitLens{},
	)
	testutil.FailErr(t, "query chat walk", err)
	var foundEffect *sourceledger.Effect
	for _, f := range walk.Files {
		for i := range f.Effects {
			if f.Effects[i].Path == promotedRel {
				e := f.Effects[i]
				foundEffect = &e
			}
		}
	}
	if foundEffect == nil {
		t.Fatalf("chat walk missing effect for %s: %+v", promotedRel, walk.Files)
	}
	if foundEffect.RootID != outsideID || foundEffect.Op != api.SourceChangeOpCreate ||
		foundEffect.CommandWindowID != windowID || foundEffect.Cause != sourceledger.CauseCommandWindow ||
		foundEffect.SessionID != "chat-1" || foundEffect.Turn != 1 || foundEffect.ToolCallID != "call-promoted" {
		t.Fatalf("attributed effect = %+v, want create in outside root %q window %q for chat-1 turn 1 call-promoted",
			foundEffect, outsideID, windowID)
	}
}

func assertChatFileIsolation(t *testing.T, ctx context.Context, sqlDB *db.Store, st *sourceledger.Store) {
	t.Helper()
	var ownerSession string
	var changed, opened int
	testutil.FailErr(t, "read source_chat_files row", sqlDB.QueryRowContext(ctx, `
		SELECT session_id, changed, opened FROM source_chat_files WHERE session_id = 'chat-1'
	`).Scan(&ownerSession, &changed, &opened))
	if ownerSession != "chat-1" || changed != 1 || opened != 0 {
		t.Fatalf("source_chat_files row = (session=%q changed=%d opened=%d), want (chat-1, 1, 0)",
			ownerSession, changed, opened)
	}
	otherLocs, err := st.ChatLocations(ctx, "chat-2")
	testutil.FailErr(t, "list independent chat-2 locations", err)
	if len(otherLocs) != 0 {
		t.Fatalf("independent chat-2 saw locations: %+v", otherLocs)
	}
}

func assertRetryAndRestartPersistence(
	t *testing.T, ctx context.Context, foreground command.ConfinedForeground, tc tools.ToolContext,
	sqlDB *db.Store, st *sourceledger.Store, outside, dbPath, blobDir string, originalLoc sourceledger.ChatLocation,
) {
	t.Helper()
	// A subsequent confined command in the same outside folder must not duplicate source_chat_locations.
	tc.Identity.UserTurn = 2
	tc.Identity.ToolCallID = "call-retry"
	tc.Effects.Out = &tools.ToolInvocationOut{}
	retryFile := filepath.Join(outside, "retry.txt")
	retryRes, retryOutcome, err := foreground.Run(ctx, map[string]any{
		"command": fmt.Sprintf("printf 'retry-child\\n' > %s", shSingleQuote(retryFile)),
		"wait_ms": float64(5000),
	}, tc)
	testutil.FailErr(t, "run retry confined command", err)
	if retryRes == nil || !retryOutcome.Finished || retryRes.ExitCode != 0 || !retryOutcome.Boundary.Applied {
		t.Fatalf("retry command = (res=%+v outcome=%+v), want finished exit 0 confined", retryRes, retryOutcome)
	}
	testutil.WaitFor(t, "retry command settles second outside file", func() bool {
		var count int
		err := sqlDB.QueryRowContext(
			ctx, `SELECT count(*) FROM source_chat_files WHERE session_id = 'chat-1' AND changed = 1`,
		).Scan(&count)
		return err == nil && count == 2
	})
	afterRetry, err := st.ChatLocations(ctx, "chat-1")
	testutil.FailErr(t, "list chat-1 locations after retry", err)
	if len(afterRetry) != 1 || afterRetry[0].ID != originalLoc.ID || afterRetry[0].AnchorIdentity != originalLoc.AnchorIdentity {
		t.Fatalf("locations after retry = %+v, want single original location %+v", afterRetry, originalLoc)
	}

	// Reopen SQLite and verify the location and file registration persist with Available=true.
	reopenedDB := testdbfixture.OpenPath(t, dbPath)
	reopenedStore := sourceledger.New(reopenedDB, blobDir, sourceledger.Timing{})
	persisted, err := reopenedStore.ChatLocations(ctx, "chat-1")
	testutil.FailErr(t, "list persisted locations after restart", err)
	if len(persisted) != 1 || persisted[0].ID != originalLoc.ID || persisted[0].SessionID != "chat-1" ||
		persisted[0].AnchorIdentity != originalLoc.AnchorIdentity || !persisted[0].Available() {
		t.Fatalf("persisted locations = %+v, want %+v with owner chat-1 and Available=true", persisted, originalLoc)
	}
	var persistedChanged int
	testutil.FailErr(t, "count persisted changed source_chat_files", reopenedDB.QueryRowContext(ctx, `
		SELECT count(*) FROM source_chat_files WHERE session_id = 'chat-1' AND changed = 1
	`).Scan(&persistedChanged))
	if persistedChanged != 2 {
		t.Fatalf("persisted changed source_chat_files = %d, want 2", persistedChanged)
	}
}
