package execution_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/actioncard"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/project/projecttest"
	"github.com/lycaon/lycaon/internal/pythonevidence"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/pkg/api"
)

func openStagedReceiptDB(t *testing.T) (string, string, *db.Store, *pythonevidence.SQLReceiptStore) {
	t.Helper()
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "portable-activity.db")
	conn := testdbfixture.OpenPath(t, dbPath)
	projects := project.NewSQLRegistry(conn)
	p, err := projecttest.CreateWithRoot(ctx, projects, t.TempDir())
	testutil.FailErr(t, "create project", err)
	repos := sessionstore.NewSQL(conn)
	sess, err := repos.Sessions.CreateWithStatus(ctx, api.CreateSessionRequest{ProjectID: p.ID}, p.ID, api.SessionStatusIdle)
	testutil.FailErr(t, "create session", err)
	return dbPath, sess.ID, conn, pythonevidence.NewSQLReceiptStore(conn)
}

type stagedRuntime struct {
	fixture  *programtest.Fixture
	registry *tools.DefaultRegistry
}

func (rt stagedRuntime) invoke(t *testing.T, ctx context.Context, source string, tc *tools.ToolContext) (string, error) {
	t.Helper()
	args := map[string]any{"command": source, "python_runtime": command.PythonRuntimeBundled}
	return rt.fixture.Invoke(t, ctx, "command", args, func(ctx context.Context, args map[string]any, prepared tools.ToolContext) (string, error) {
		if tc.Identity.SessionID != prepared.Identity.SessionID || tc.Identity.ProjectID != prepared.Identity.ProjectID {
			t.Fatal("installed program and parent receipt must share a session and project")
		}
		if tc.Effects.Out == nil {
			tc.Effects.Out = &tools.ToolInvocationOut{}
		}
		tc.Identity.ToolCallID = prepared.Identity.ToolCallID
		tc.Invocation = prepared.Invocation
		tc.Host = prepared.Host
		tc.Turn.TurnOfferedToolNames = []string{"command"}
		tc.Files.FileChangeReview = func(context.Context, []tools.FileChange) error { return nil }
		return rt.registry.Run(ctx, "command", args, *tc)
	})
}

func runRegisteredPythonWithOut(t *testing.T, ctx context.Context, rt stagedRuntime, source string, tc tools.ToolContext) (*tools.ToolInvocationOut, api.ActionDescriptor, error) {
	t.Helper()
	out := &tools.ToolInvocationOut{}
	tc.Effects.Out = out
	raw, err := rt.invoke(t, ctx, source, &tc)
	if err != nil {
		return out, api.ActionDescriptor{}, err
	}
	var result command.ProgramOutcome
	testutil.FailErr(t, "decode command result", json.Unmarshal([]byte(raw), &result))
	if len(result.PythonRuntimes) != 1 || len(out.Facts.PythonStageRuntimes) != 1 || out.CommandProgram == nil {
		t.Fatalf("missing command activity: %+v", result)
	}
	stage := result.PythonRuntimes[0]
	if stage.ReceiptID == "" || stage.ReceiptID != out.PythonReceiptID || result.ProgramID != out.CommandProgram.ID {
		t.Fatalf("unlinked receipt: %+v", stage)
	}
	tr := api.ToolResult{Tool: "command", ToolCallID: tc.Identity.ToolCallID, ToolArgs: map[string]any{"command": source, "python_runtime": "bundled"}, Content: raw, CommandProgram: out.CommandProgram, CardFacts: out.CardFacts, PythonReceiptID: out.PythonReceiptID}
	for _, activity := range out.CommandProgram.Activities {
		if !slices.Contains(activity.ExecutionIDs, stage.StageExecutionID) {
			continue
		}
		desc := actioncard.ForActivity(*out.CommandProgram, activity, tr, nil)
		for _, link := range desc.Links {
			if slices.Contains(link.Receipts, api.ActionReceiptScope{ProgramID: result.ProgramID, ActivityID: activity.ID}) {
				return out, desc, nil
			}
		}
	}
	t.Fatalf("stage %s missing linked activity: %+v", stage.StageExecutionID, out.CommandProgram)
	return nil, api.ActionDescriptor{}, nil
}

func requireLandedFiles(t *testing.T, store *pythonevidence.SQLReceiptStore, out *tools.ToolInvocationOut, paths ...string) {
	t.Helper()
	rec, _, err := store.LoadPythonReceipt(t.Context(), out.PythonReceiptID)
	testutil.FailErr(t, "load landed changes", err)
	var got []string
	for _, change := range rec.Changes {
		if !change.IsDir && change.Operation != "mkdir" {
			got = append(got, change.Target.RelPath)
		}
	}
	slices.Sort(got)
	slices.Sort(paths)
	if !slices.Equal(slices.Compact(got), paths) {
		t.Fatalf("landed files %v, want %v", got, paths)
	}
}

func factOfKind(facts []api.ActionFact, kind api.ActionFactKind) (api.ActionFact, bool) {
	for _, f := range facts {
		if f.Kind == kind {
			return f, true
		}
	}
	return api.ActionFact{}, false
}

// TestPortableActivityStagedGuestA13A14A15A16A18 executes registered `command`
// in the actual staged Portable Python WASI guest for A13, A14, A15, A16, and A18,
// verifying card facts, action descriptors, file edits, and durable SQLite
// receipts against the same underlying executions.
func TestPortableActivityStagedGuestA13A14A15A16A18(t *testing.T) {
	runtime, _ := buildInstalledExecutionRuntime(t)
	ctx := context.Background()
	dbPath, sessionID, conn, store := openStagedReceiptDB(t)
	runtime.Host.Commands.PortablePython().SetReceiptStore(store)
	rt := bindInstalledSession(t, runtime, sessionID)

	t.Run("A13_outcomes_in_staged_guest", func(t *testing.T) {
		runStagedA13(t, ctx, rt, sessionID)
	})
	t.Run("A14_distinct_landed_files_and_failed_script_with_changes", func(t *testing.T) {
		runStagedA14(t, ctx, rt, sessionID, store)
	})
	t.Run("A15_disk_text_unsaved_editor_and_binary_PDF_same_event", func(t *testing.T) {
		runStagedA15(t, ctx, rt, sessionID, store)
	})
	t.Run("A16_discarded_exception_write_and_live_editor_conflict_record_no_edit", func(t *testing.T) {
		runStagedA16Core(t, ctx, rt, sessionID, store)
	})
	t.Run("A16_partial_move_source_removal_failure_in_staged_guest", func(t *testing.T) {
		runStagedA16PartialMove(t, ctx, rt, sessionID, store)
	})
	t.Run("A18_20_reads_chunked_unread_import_and_2_writes_across_restart", func(t *testing.T) {
		runStagedA18(t, ctx, rt, sessionID, dbPath, conn, store)
	})
}

func runStagedA13(t *testing.T, ctx context.Context, rt stagedRuntime, sessionID string) {
	ws := t.TempDir()
	tc := workspaceTC(sessionID, "implement", "", ws)

	// 1. Exit 0
	out, desc, err := runRegisteredPythonWithOut(t, ctx, rt, pythonInput("print('ok')"), tc)
	testutil.FailErr(t, "A13 exit 0", err)
	resFact, ok := factOfKind(desc.Facts, api.ActionFactResult)
	if !ok || resFact.Outcome != "completed" || resFact.ExitCode != nil || out.Facts.PythonStageRuntimes[0].ExitCode != 0 || desc.Status != "done" {
		t.Fatalf("A13 exit 0 = status=%q fact=%+v", desc.Status, resFact)
	}

	// 2. Raised exception -> exit 1, error
	out, desc, err = runRegisteredPythonWithOut(t, ctx, rt, pythonInput("raise RuntimeError('boom')"), tc)
	testutil.FailErr(t, "A13 exception", err)
	resFact, ok = factOfKind(desc.Facts, api.ActionFactResult)
	if !ok || resFact.Outcome != "failed" || resFact.ExitCode != nil || out.Facts.PythonStageRuntimes[0].ExitCode != 1 || desc.Status != "error" {
		t.Fatalf("A13 exception = status=%q fact=%+v", desc.Status, resFact)
	}

	// 3. Host stop (mutation attempted on read-only worker profile)
	roTC := workspaceTC(sessionID, "worker_readonly", "implement_investigate", ws)
	_, desc, err = runRegisteredPythonWithOut(t, ctx, rt, pythonInput("open('blocked.txt', 'w').write('nope')"), roTC)
	testutil.FailErr(t, "A13 host stop", err)
	resFact, ok = factOfKind(desc.Facts, api.ActionFactResult)
	stopFact, hasStop := factOfKind(desc.Facts, api.ActionFactStoppedBy)
	if !ok || resFact.Outcome != "refused" || !hasStop || stopFact.Code == "" || desc.Status != "error" {
		t.Fatalf("A13 host stop = status=%q result=%+v stop=%+v", desc.Status, resFact, stopFact)
	}

	// 4. Cancelled
	cancelCtx, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
	defer cancel()
	out, desc, err = runRegisteredPythonWithOut(t, cancelCtx, rt, pythonInput("import time\ntime.sleep(5)"), tc)
	testutil.FailErr(t, "A13 cancel", err)
	resFact, ok = factOfKind(desc.Facts, api.ActionFactResult)
	if !ok || resFact.Outcome != "refused" || out.Facts.PythonStageRuntimes[0].StopCode != string(pythonruntime.StopCancelled) || desc.Status != "error" {
		t.Fatalf("A13 cancel = status=%q outcome=%q stage=%+v", desc.Status, resFact.Outcome, out.Facts.PythonStageRuntimes[0])
	}

	// 5. Preview server
	out, desc, err = runRegisteredPythonWithOut(t, ctx, rt, "python3 -m http.server --bind 127.0.0.1 0", tc)
	testutil.FailErr(t, "A13 preview", err)
	resFact, ok = factOfKind(desc.Facts, api.ActionFactResult)
	if !ok || resFact.Outcome != "completed" || resFact.ExitCode != nil || out.Facts.PythonStageRuntimes[0].ExitCode != 0 || desc.Status != "done" {
		t.Fatalf("A13 preview = status=%q result=%+v", desc.Status, resFact)
	}

	// 6. Refusal before Python ran (invalid args)
	out = &tools.ToolInvocationOut{}
	tc.Effects.Out = out
	raw, err := rt.invoke(t, ctx, "", &tc)
	if err == nil {
		var refused command.ProgramOutcome
		testutil.FailErr(t, "decode refusal", json.Unmarshal([]byte(raw), &refused))
		if refused.Refusal == nil {
			t.Fatal("invalid source accepted")
		}
	}
	if out.PythonReceiptID != "" || len(out.Facts.PythonStageRuntimes) != 0 {
		t.Fatal("preflight refusal recorded guest execution")
	}
}

func runStagedA14(t *testing.T, ctx context.Context, rt stagedRuntime, sessionID string, store *pythonevidence.SQLReceiptStore) {
	ws := t.TempDir()
	testutil.FailErr(t, "seed move src", os.WriteFile(filepath.Join(ws, "src.txt"), []byte("hello\n"), 0o644))
	tc := workspaceTC(sessionID, "implement", "", ws)

	// Double write + mkdir + move -> 2 distinct landed files (dup.txt + dst.txt; subdir excluded).
	out, desc, err := runRegisteredPythonWithOut(t, ctx, rt, pythonInput("import os\nopen('dup.txt','w').write('v1\\n')\nopen('dup.txt','w').write('v2\\n')\nos.makedirs('subdir', exist_ok=True)\nos.rename('src.txt', 'dst.txt')"), tc)
	testutil.FailErr(t, "A14 distinct count", err)
	if desc.Status != "done" {
		t.Fatalf("A14 status %s", desc.Status)
	}
	requireLandedFiles(t, store, out, "dup.txt", "dst.txt")

	// Partial settlement: earlier disk write lands before a later live-editor
	// conflict fails settlement. Disk,
	// FileEdits, and SQLite receipt all agree.
	wsPartial := t.TempDir()
	testutil.FailErr(t, "seed a_landed.txt", os.WriteFile(filepath.Join(wsPartial, "a_landed.txt"), []byte("before\n"), 0o644))
	testutil.FailErr(t, "seed z_conflict.txt", os.WriteFile(filepath.Join(wsPartial, "z_conflict.txt"), []byte("base\n"), 0o644))
	editor := &acceptanceEditorStub{
		docs: map[string]tools.EditorDocumentText{
			"root-main:z_conflict.txt": {
				ID:       "doc-z-conflict",
				Path:     "z_conflict.txt",
				Revision: 3,
				Text:     "editor-v3\n",
				Dirty:    true,
			},
		},
	}
	partialTC := workspaceTC(sessionID, "implement", "", wsPartial)
	partialTC.Source.EditorDocuments = &bumpingConflictEditor{acceptanceEditorStub: editor, key: "root-main:z_conflict.txt"}
	partialOut, partialDesc, err := runRegisteredPythonWithOut(t, ctx, rt, pythonInput("open('a_landed.txt','w').write('after\\n')\ncur = open('z_conflict.txt').read()\nopen('z_conflict.txt','w').write(cur + 'guest\\n')"), partialTC)
	testutil.FailErr(t, "A14 partial settlement", err)
	if partialDesc.Status != "error" {
		t.Fatalf("A14 partial status %s", partialDesc.Status)
	}
	requireLandedFiles(t, store, partialOut, "a_landed.txt")
	gotDisk, err := os.ReadFile(filepath.Join(wsPartial, "a_landed.txt"))
	testutil.FailErr(t, "read a_landed.txt", err)
	if string(gotDisk) != "after\n" {
		t.Fatalf("A14 partial settlement disk = %q, want %q", string(gotDisk), "after\n")
	}
	if len(partialOut.FileEdits) != 1 || partialOut.FileEdits[0].Path != "a_landed.txt" {
		t.Fatalf("A14 partial settlement FileEdits = %+v", partialOut.FileEdits)
	}
	pRec, _, err := store.LoadPythonReceipt(ctx, partialOut.PythonReceiptID)
	testutil.FailErr(t, "A14 partial settlement receipt", err)
	if len(pRec.Changes) != 1 || len(pRec.Conflicts) != 1 {
		t.Fatalf("A14 partial settlement receipt changes=%d conflicts=%d", len(pRec.Changes), len(pRec.Conflicts))
	}
}

func runStagedA15(t *testing.T, ctx context.Context, rt stagedRuntime, sessionID string, store *pythonevidence.SQLReceiptStore) {
	ws := t.TempDir()
	testutil.FailErr(t, "seed disk.txt", os.WriteFile(filepath.Join(ws, "disk.txt"), []byte("disk-before\n"), 0o644))
	testutil.FailErr(t, "seed open.txt", os.WriteFile(filepath.Join(ws, "open.txt"), []byte("on-disk-stale\n"), 0o644))
	editor := &acceptanceEditorStub{
		docs: map[string]tools.EditorDocumentText{
			"root-main:open.txt": {
				ID:       "doc-open",
				Path:     "open.txt",
				Revision: 4,
				Text:     "unsaved-draft-before\n",
				Dirty:    true,
			},
		},
	}
	tc := workspaceTC(sessionID, "implement", "", ws)
	tc.Source.EditorDocuments = editor

	code := "open('disk.txt','w').write('disk-after\\n')\n" +
		"cur = open('open.txt').read()\n" +
		"assert cur == 'unsaved-draft-before\\n', repr(cur)\n" +
		"open('open.txt','w').write(cur + 'appended\\n')\n" +
		"open('report.pdf','wb').write(b'%PDF-1.4\\n\\x00\\x01\\x02binary')\n"
	out, desc, err := runRegisteredPythonWithOut(t, ctx, rt, pythonInput(code), tc)
	testutil.FailErr(t, "A15 run", err)

	if desc.Status != "done" {
		t.Fatalf("A15 status %s", desc.Status)
	}
	requireLandedFiles(t, store, out, "open.txt", "disk.txt", "report.pdf")
	if len(out.FileEdits) != 2 {
		t.Fatalf("A15 file edits count = %d, want 2 (PDF excluded): %+v", len(out.FileEdits), out.FileEdits)
	}
	editsByPath := map[string]api.FileEditSnapshot{}
	for _, e := range out.FileEdits {
		editsByPath[e.Path] = e
	}
	if d, ok := editsByPath["disk.txt"]; !ok || d.Before == nil || *d.Before != "disk-before\n" || d.After != "disk-after\n" {
		t.Fatalf("A15 disk.txt edit = %+v", d)
	}
	if o, ok := editsByPath["open.txt"]; !ok || o.Before == nil || *o.Before != "unsaved-draft-before\n" || o.After != "unsaved-draft-before\nappended\n" {
		t.Fatalf("A15 open.txt edit = %+v", o)
	}
	if _, hasPDF := editsByPath["report.pdf"]; hasPDF {
		t.Fatal("A15 report.pdf must not appear in text FileEdits")
	}
	if out.PythonReceiptID == "" {
		t.Fatal("A15 expected stored PythonReceiptID")
	}
	rec, _, err := store.LoadPythonReceipt(ctx, out.PythonReceiptID)
	testutil.FailErr(t, "A15 load receipt", err)
	if rec.SessionID != sessionID || len(rec.Changes) != 3 {
		t.Fatalf("A15 receipt session=%q changes=%d (want 3)", rec.SessionID, len(rec.Changes))
	}
}

func runStagedA16Core(t *testing.T, ctx context.Context, rt stagedRuntime, sessionID string, store *pythonevidence.SQLReceiptStore) {
	ws := t.TempDir()
	tc := workspaceTC(sessionID, "implement", "", ws)

	// 1. Write discarded by an exception in the staged guest -> 0 edits, 0 changed, file absent on disk.
	out, desc, err := runRegisteredPythonWithOut(t, ctx, rt, pythonInput("open('discarded.txt','w').write('should not land\\n')\nraise RuntimeError('abort')"), tc)
	testutil.FailErr(t, "A16 discarded exception run", err)
	if desc.Status != "error" || len(out.FileEdits) != 0 {
		t.Fatalf("A16 discarded exception = status=%q edits=%+v", desc.Status, out.FileEdits)
	}
	requireLandedFiles(t, store, out)
	if _, statErr := os.Stat(filepath.Join(ws, "discarded.txt")); !os.IsNotExist(statErr) {
		t.Fatalf("A16 discarded.txt unexpectedly exists on disk: %v", statErr)
	}

	// 2. Live editor conflict -> 0 edits, 0 changed, 1 receipt conflict.
	testutil.FailErr(t, "seed conflict.txt", os.WriteFile(filepath.Join(ws, "conflict.txt"), []byte("base\n"), 0o644))
	editor := &acceptanceEditorStub{
		docs: map[string]tools.EditorDocumentText{
			"root-main:conflict.txt": {
				ID:       "doc-conflict",
				Path:     "conflict.txt",
				Revision: 2,
				Text:     "editor-v2\n",
				Dirty:    true,
			},
		},
	}
	tc.Source.EditorDocuments = &bumpingConflictEditor{acceptanceEditorStub: editor, key: "root-main:conflict.txt"}

	out, desc, err = runRegisteredPythonWithOut(t, ctx, rt, pythonInput("t = open('conflict.txt').read()\nopen('conflict.txt','w').write(t + 'guest\\n')"), tc)
	testutil.FailErr(t, "A16 conflict run", err)
	if len(out.FileEdits) != 0 {
		t.Fatalf("A16 conflict recorded unexpected edits: %+v", out.FileEdits)
	}
	requireLandedFiles(t, store, out)
	rec, _, err := store.LoadPythonReceipt(ctx, out.PythonReceiptID)
	testutil.FailErr(t, "A16 load receipt", err)
	if rec.SessionID != sessionID || len(rec.Changes) != 0 || len(rec.Conflicts) != 1 {
		t.Fatalf("A16 receipt session=%q changes=%d conflicts=%d", rec.SessionID, len(rec.Changes), len(rec.Conflicts))
	}
}

func runStagedA16PartialMove(t *testing.T, ctx context.Context, rt stagedRuntime, sessionID string, store *pythonevidence.SQLReceiptStore) {
	if os.Geteuid() == 0 {
		t.Skip("POSIX directory 0555 removal denial requires non-root user")
	}
	ws := t.TempDir()
	roDir := filepath.Join(ws, "ro_dir")
	testutil.FailErr(t, "mkdir ro_dir", os.MkdirAll(roDir, 0o755))
	srcPath := filepath.Join(roDir, "src.txt")
	testutil.FailErr(t, "seed ro_dir/src.txt", os.WriteFile(srcPath, []byte("original\n"), 0o644))
	testutil.FailErr(t, "chmod ro_dir 0555", os.Chmod(roDir, 0o555))
	defer func() { _ = os.Chmod(roDir, 0o755) }()

	tc := workspaceTC(sessionID, "implement", "", ws)
	out, desc, err := runRegisteredPythonWithOut(t, ctx, rt, pythonInput("import os\nopen('ro_dir/src.txt','w').write('moved-body\\n')\nos.rename('ro_dir/src.txt','dst.txt')"), tc)
	testutil.FailErr(t, "A16 partial move run", err)
	// Destination write landed on disk while source removal failed (EACCES on 0555 ro_dir).
	gotDst, err := os.ReadFile(filepath.Join(ws, "dst.txt"))
	testutil.FailErr(t, "read dst.txt", err)
	if string(gotDst) != "moved-body\n" {
		t.Fatalf("A16 partial move dst.txt = %q, want %q", string(gotDst), "moved-body\n")
	}
	if _, err := os.Stat(srcPath); err != nil {
		t.Fatalf("A16 partial move expected ro_dir/src.txt to remain on disk: %v", err)
	}
	if desc.Status != "error" {
		t.Fatalf("A16 partial move status = %q, want error (facts=%+v)", desc.Status, desc.Facts)
	}
	requireLandedFiles(t, store, out, "dst.txt")
	if len(out.FileEdits) != 1 || out.FileEdits[0].Path != "dst.txt" || out.FileEdits[0].Before != nil || out.FileEdits[0].After != "moved-body\n" {
		t.Fatalf("A16 partial move FileEdits = %+v, want single created dst.txt edit", out.FileEdits)
	}
	rec, _, err := store.LoadPythonReceipt(ctx, out.PythonReceiptID)
	testutil.FailErr(t, "A16 partial move load receipt", err)
	if len(rec.Changes) != 1 || rec.Changes[0].Target.RelPath != "dst.txt" {
		t.Fatalf("A16 partial move receipt changes = %+v, want [dst.txt]", rec.Changes)
	}
}

func runStagedA18(t *testing.T, ctx context.Context, rt stagedRuntime, sessionID, dbPath string, conn *db.Store, store *pythonevidence.SQLReceiptStore) {
	ws := t.TempDir()
	for i := 0; i < 20; i++ {
		name := fmt.Sprintf("f%02d.txt", i)
		testutil.FailErr(t, "seed "+name, os.WriteFile(filepath.Join(ws, name), []byte(strings.Repeat("line\n", 10)), 0o644))
	}
	testutil.FailErr(t, "seed unread.txt", os.WriteFile(filepath.Join(ws, "unread.txt"), []byte("never read\n"), 0o644))
	tc := workspaceTC(sessionID, "implement", "", ws)

	code := "import json\n" +
		"for i in range(20):\n" +
		"    with open(f'f{i:02d}.txt') as fh:\n" +
		"        _ = fh.read()\n" +
		"with open('f00.txt') as fh:\n" +
		"    while fh.read(8):\n" +
		"        pass\n" +
		"fh_unread = open('unread.txt')\n" +
		"fh_unread.close()\n" +
		"open('out1.txt','w').write(json.dumps({'ok': True}))\n" +
		"open('out2.txt','w').write('done\\n')\n"
	out, desc, err := runRegisteredPythonWithOut(t, ctx, rt, pythonInput(code), tc)
	testutil.FailErr(t, "A18 run", err)
	if out.PythonReceiptID == "" || len(desc.Links) == 0 {
		t.Fatalf("A18 expected receipt link: receiptID=%q links=%+v", out.PythonReceiptID, desc.Links)
	}
	before, beforeRev, err := store.LoadPythonReceipt(ctx, out.PythonReceiptID)
	testutil.FailErr(t, "A18 load before restart", err)
	if before.SessionID != sessionID || len(before.Reads) != 20 || len(before.Changes) != 2 {
		t.Fatalf("A18 before restart: session=%q reads=%d changes=%d", before.SessionID, len(before.Reads), len(before.Changes))
	}
	// Close and reopen SQLite DB to verify restart durability.
	testutil.FailErr(t, "close db", conn.Close())
	reopened := testdbfixture.OpenPath(t, dbPath)
	after, afterRev, err := pythonevidence.NewSQLReceiptStore(reopened).LoadPythonReceipt(ctx, out.PythonReceiptID)
	testutil.FailErr(t, "A18 load after restart", err)
	if after.SessionID != sessionID || len(after.Reads) != 20 || len(after.Changes) != 2 || afterRev != beforeRev {
		t.Fatalf("A18 after restart: session=%q reads=%d changes=%d rev=%q want %q", after.SessionID, len(after.Reads), len(after.Changes), afterRev, beforeRev)
	}
}

type bumpingConflictEditor struct {
	*acceptanceEditorStub
	key string
}

func (b *bumpingConflictEditor) ApplyAgentEdit(ctx context.Context, projectID string, edit tools.EditorDocumentEdit) (tools.EditorDocumentApplied, error) {
	b.acceptanceEditorStub.mu.Lock()
	if d, ok := b.acceptanceEditorStub.docs[b.key]; ok {
		d.Revision++
		b.acceptanceEditorStub.docs[b.key] = d
	}
	b.acceptanceEditorStub.mu.Unlock()
	return b.acceptanceEditorStub.ApplyAgentEdit(ctx, projectID, edit)
}
