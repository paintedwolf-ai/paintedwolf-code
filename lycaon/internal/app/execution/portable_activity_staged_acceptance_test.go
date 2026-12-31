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
	"github.com/lycaon/lycaon/internal/app/execution"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/documentcore"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/project/projecttest"
	"github.com/lycaon/lycaon/internal/pythonevidence"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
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

func runRegisteredPythonWithOut(
	t *testing.T,
	ctx context.Context,
	rt execution.Runtime,
	args map[string]any,
	tc tools.ToolContext,
) (portablepython.ToolResponse, *tools.ToolInvocationOut, api.ActionDescriptor, error) {
	t.Helper()
	out := &tools.ToolInvocationOut{}
	tc.Effects.Out = out
	raw, err := rt.Host.Registry.Run(ctx, "python", args, tc)
	if err != nil {
		return portablepython.ToolResponse{}, out, api.ActionDescriptor{}, err
	}
	var resp portablepython.ToolResponse
	testutil.FailErr(t, "decode ToolResponse", json.Unmarshal([]byte(raw), &resp))
	tr := api.ToolResult{
		Tool:            "python",
		ToolCallID:      tc.Identity.ToolCallID,
		ToolArgs:        args,
		Content:         raw,
		Outcome:         api.ToolResultOutcomeCompleted,
		CardFacts:       out.CardFacts,
		PythonReceiptID: out.PythonReceiptID,
	}
	desc := actioncard.ForResult(actioncard.ResultInput{Result: tr})
	if desc == nil {
		t.Fatal("expected non-nil ActionDescriptor for python ToolResult")
	}
	return resp, out, *desc, nil
}

func factOfKind(facts []api.ActionFact, kind api.ActionFactKind) (api.ActionFact, bool) {
	for _, f := range facts {
		if f.Kind == kind {
			return f, true
		}
	}
	return api.ActionFact{}, false
}

// TestPortableActivityStagedGuestA13A14A15A16A18 executes registered `python`
// in the actual staged Portable Python WASI guest for A13, A14, A15, A16, and A18,
// verifying card facts, action descriptors, file edits, and durable SQLite
// receipts against the same underlying executions.
func TestPortableActivityStagedGuestA13A14A15A16A18(t *testing.T) {
	rt, _ := buildInstalledExecutionRuntime(t)
	ctx := context.Background()
	dbPath, sessionID, conn, store := openStagedReceiptDB(t)
	rt.Host.Commands.PortablePython().SetReceiptStore(store)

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

func runStagedA13(t *testing.T, ctx context.Context, rt execution.Runtime, sessionID string) {
	ws := t.TempDir()
	tc := workspaceTC(sessionID, "implement", "", ws)

	// 1. Exit 0
	_, _, desc, err := runRegisteredPythonWithOut(t, ctx, rt, map[string]any{
		"purpose": "Check exit zero",
		"code":    "print('ok')",
	}, tc)
	testutil.FailErr(t, "A13 exit 0", err)
	resFact, ok := factOfKind(desc.Facts, api.ActionFactResult)
	if !ok || resFact.Outcome != "passed" || resFact.ExitCode == nil || *resFact.ExitCode != 0 || desc.Status != "done" {
		t.Fatalf("A13 exit 0 = status=%q fact=%+v", desc.Status, resFact)
	}

	// 2. Raised exception -> exit 1, error
	_, _, desc, err = runRegisteredPythonWithOut(t, ctx, rt, map[string]any{
		"purpose": "Check raised exception",
		"code":    "raise RuntimeError('boom')",
	}, tc)
	testutil.FailErr(t, "A13 exception", err)
	resFact, ok = factOfKind(desc.Facts, api.ActionFactResult)
	if !ok || resFact.Outcome != "failed" || resFact.ExitCode == nil || *resFact.ExitCode != 1 || desc.Status != "error" {
		t.Fatalf("A13 exception = status=%q fact=%+v", desc.Status, resFact)
	}

	// 3. Host stop (mutation attempted on read-only worker profile)
	roTC := workspaceTC(sessionID, "worker_readonly", "implement_investigate", ws)
	_, _, desc, err = runRegisteredPythonWithOut(t, ctx, rt, map[string]any{
		"purpose": "Check host stop",
		"code":    "open('blocked.txt', 'w').write('nope')",
	}, roTC)
	testutil.FailErr(t, "A13 host stop", err)
	resFact, ok = factOfKind(desc.Facts, api.ActionFactResult)
	stopFact, hasStop := factOfKind(desc.Facts, api.ActionFactStoppedBy)
	if !ok || resFact.Outcome != "failed" || !hasStop || stopFact.Code == "" || desc.Status != "error" {
		t.Fatalf("A13 host stop = status=%q result=%+v stop=%+v", desc.Status, resFact, stopFact)
	}

	// 4. Cancelled
	cancelCtx, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
	defer cancel()
	_, _, desc, err = runRegisteredPythonWithOut(t, cancelCtx, rt, map[string]any{
		"purpose": "Check cancel",
		"code":    "import time\ntime.sleep(5)",
	}, tc)
	testutil.FailErr(t, "A13 cancel", err)
	resFact, ok = factOfKind(desc.Facts, api.ActionFactResult)
	if !ok || resFact.Outcome != "interrupted" || desc.Status != "error" {
		t.Fatalf("A13 cancel = status=%q result=%+v", desc.Status, resFact)
	}

	// 5. Preview server
	_, _, desc, err = runRegisteredPythonWithOut(t, ctx, rt, map[string]any{
		"purpose": "Start preview",
		"module":  "http.server",
		"args":    []any{"0"},
	}, tc)
	testutil.FailErr(t, "A13 preview", err)
	resFact, ok = factOfKind(desc.Facts, api.ActionFactResult)
	if !ok || resFact.Outcome != "completed" || resFact.ExitCode != nil || desc.Status != "done" {
		t.Fatalf("A13 preview = status=%q result=%+v", desc.Status, resFact)
	}

	// 6. Refusal before Python ran (invalid args)
	_, out, _, err := runRegisteredPythonWithOut(t, ctx, rt, map[string]any{
		"purpose": "Refused call",
	}, tc)
	if err == nil {
		t.Fatal("A13 refusal: expected validation error")
	}
	if len(out.CardFacts) != 0 {
		t.Fatalf("A13 refusal stated unexpected card facts: %+v", out.CardFacts)
	}
}

func runStagedA14(t *testing.T, ctx context.Context, rt execution.Runtime, sessionID string, store *pythonevidence.SQLReceiptStore) {
	ws := t.TempDir()
	testutil.FailErr(t, "seed move src", os.WriteFile(filepath.Join(ws, "src.txt"), []byte("hello\n"), 0o644))
	tc := workspaceTC(sessionID, "implement", "", ws)

	// Double write + mkdir + move -> 2 distinct landed files (dup.txt + dst.txt; subdir excluded).
	_, out, desc, err := runRegisteredPythonWithOut(t, ctx, rt, map[string]any{
		"purpose": "Write twice, mkdir, and move",
		"code":    "import os\nopen('dup.txt','w').write('v1\\n')\nopen('dup.txt','w').write('v2\\n')\nos.makedirs('subdir', exist_ok=True)\nos.rename('src.txt', 'dst.txt')",
	}, tc)
	testutil.FailErr(t, "A14 distinct count", err)
	changed, ok := factOfKind(desc.Facts, api.ActionFactChanged)
	if desc.Status != "done" || !ok || changed.Files != 2 || len(desc.Row) != 1 || desc.Row[0] != api.ActionFactChanged {
		t.Fatalf("A14 distinct count = status=%q row=%v changed=%+v facts=%+v", desc.Status, desc.Row, changed, desc.Facts)
	}
	if out.PythonReceiptID == "" {
		t.Fatal("A14 expected stored PythonReceiptID")
	}

	// Partial settlement: earlier disk write lands before a later live-editor
	// conflict fails settlement -> failed row retains changed=1, and disk,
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
	partialTC.Source.EditorDocuments = &bumpingConflictEditor{inner: editor, key: "root-main:z_conflict.txt"}
	_, partialOut, partialDesc, err := runRegisteredPythonWithOut(t, ctx, rt, map[string]any{
		"purpose": "Partial settlement with landed write and later conflict",
		"code":    "open('a_landed.txt','w').write('after\\n')\ncur = open('z_conflict.txt').read()\nopen('z_conflict.txt','w').write(cur + 'guest\\n')",
	}, partialTC)
	testutil.FailErr(t, "A14 partial settlement", err)
	pChanged, hasChanged := factOfKind(partialDesc.Facts, api.ActionFactChanged)
	if partialDesc.Status != "error" || !hasChanged || pChanged.Files != 1 || len(partialDesc.Row) != 2 || partialDesc.Row[0] != api.ActionFactResult || partialDesc.Row[1] != api.ActionFactChanged {
		t.Fatalf("A14 partial settlement = status=%q row=%v facts=%+v", partialDesc.Status, partialDesc.Row, partialDesc.Facts)
	}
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

func runStagedA15(t *testing.T, ctx context.Context, rt execution.Runtime, sessionID string, store *pythonevidence.SQLReceiptStore) {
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
	_, out, desc, err := runRegisteredPythonWithOut(t, ctx, rt, map[string]any{
		"purpose": "Edit disk, open buffer, and write PDF",
		"code":    code,
	}, tc)
	testutil.FailErr(t, "A15 run", err)

	changed, ok := factOfKind(desc.Facts, api.ActionFactChanged)
	if !ok || changed.Files != 3 {
		t.Fatalf("A15 changed files = %+v (want 3)", changed)
	}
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

func runStagedA16Core(t *testing.T, ctx context.Context, rt execution.Runtime, sessionID string, store *pythonevidence.SQLReceiptStore) {
	ws := t.TempDir()
	tc := workspaceTC(sessionID, "implement", "", ws)

	// 1. Write discarded by an exception in the staged guest -> 0 edits, 0 changed, file absent on disk.
	_, out, desc, err := runRegisteredPythonWithOut(t, ctx, rt, map[string]any{
		"purpose": "Write then raise exception",
		"code":    "open('discarded.txt','w').write('should not land\\n')\nraise RuntimeError('abort')",
	}, tc)
	testutil.FailErr(t, "A16 discarded exception run", err)
	if desc.Status != "error" || len(out.FileEdits) != 0 {
		t.Fatalf("A16 discarded exception = status=%q edits=%+v", desc.Status, out.FileEdits)
	}
	if changed, ok := factOfKind(desc.Facts, api.ActionFactChanged); ok && changed.Files != 0 {
		t.Fatalf("A16 discarded exception counted changed files: %+v", changed)
	}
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
	tc.Source.EditorDocuments = &bumpingConflictEditor{inner: editor, key: "root-main:conflict.txt"}

	_, out, desc, err = runRegisteredPythonWithOut(t, ctx, rt, map[string]any{
		"purpose": "Trigger editor conflict",
		"code":    "t = open('conflict.txt').read()\nopen('conflict.txt','w').write(t + 'guest\\n')",
	}, tc)
	testutil.FailErr(t, "A16 conflict run", err)
	if len(out.FileEdits) != 0 {
		t.Fatalf("A16 conflict recorded unexpected edits: %+v", out.FileEdits)
	}
	if changed, ok := factOfKind(desc.Facts, api.ActionFactChanged); ok && changed.Files != 0 {
		t.Fatalf("A16 conflict counted changed files: %+v", changed)
	}
	rec, _, err := store.LoadPythonReceipt(ctx, out.PythonReceiptID)
	testutil.FailErr(t, "A16 load receipt", err)
	if rec.SessionID != sessionID || len(rec.Changes) != 0 || len(rec.Conflicts) != 1 {
		t.Fatalf("A16 receipt session=%q changes=%d conflicts=%d", rec.SessionID, len(rec.Changes), len(rec.Conflicts))
	}
}

func runStagedA16PartialMove(t *testing.T, ctx context.Context, rt execution.Runtime, sessionID string, store *pythonevidence.SQLReceiptStore) {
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
	_, out, desc, err := runRegisteredPythonWithOut(t, ctx, rt, map[string]any{
		"purpose": "Modify and move from read-only parent dir",
		"code":    "import os\nopen('ro_dir/src.txt','w').write('moved-body\\n')\nos.rename('ro_dir/src.txt','dst.txt')",
	}, tc)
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
	changed, hasChanged := factOfKind(desc.Facts, api.ActionFactChanged)
	if !hasChanged || changed.Files != 1 {
		t.Fatalf("A16 partial move changed = %+v (has=%v), want 1", changed, hasChanged)
	}
	if len(out.FileEdits) != 1 || out.FileEdits[0].Path != "dst.txt" || out.FileEdits[0].Before != nil || out.FileEdits[0].After != "moved-body\n" {
		t.Fatalf("A16 partial move FileEdits = %+v, want single created dst.txt edit", out.FileEdits)
	}
	rec, _, err := store.LoadPythonReceipt(ctx, out.PythonReceiptID)
	testutil.FailErr(t, "A16 partial move load receipt", err)
	if len(rec.Changes) != 1 || rec.Changes[0].Target.RelPath != "dst.txt" {
		t.Fatalf("A16 partial move receipt changes = %+v, want [dst.txt]", rec.Changes)
	}
}

func runStagedA18(t *testing.T, ctx context.Context, rt execution.Runtime, sessionID, dbPath string, conn *db.Store, store *pythonevidence.SQLReceiptStore) {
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
	_, out, desc, err := runRegisteredPythonWithOut(t, ctx, rt, map[string]any{
		"purpose": "Read twenty and write two",
		"code":    code,
	}, tc)
	testutil.FailErr(t, "A18 run", err)
	if out.PythonReceiptID == "" || len(desc.Links) == 0 {
		t.Fatalf("A18 expected receipt link: receiptID=%q links=%+v", out.PythonReceiptID, desc.Links)
	}
	// A receipt link names its stored receipt by program ID; only input and
	// output links carry a content reference.
	var receipts []api.ActionReceiptScope
	for _, link := range desc.Links {
		if link.Kind == "receipt" {
			receipts = append(receipts, link.Receipts...)
		}
	}
	if want := []api.ActionReceiptScope{{ProgramID: out.PythonReceiptID}}; !slices.Equal(receipts, want) {
		t.Fatalf("A18 receipt links %+v name %+v, want %+v", desc.Links, receipts, want)
	}
	verifyReceipt := func(label string, rec pythonevidence.PythonReceipt) {
		t.Helper()
		if rec.SessionID != sessionID || len(rec.Reads) != 20 || len(rec.Changes) != 2 {
			t.Fatalf("%s: session=%q reads=%d changes=%d", label, rec.SessionID, len(rec.Reads), len(rec.Changes))
		}
		readByPath := make(map[string]pythonevidence.ReceiptRead, len(rec.Reads))
		for _, r := range rec.Reads {
			readByPath[r.Target.RelPath] = r
		}
		if _, leaked := readByPath["unread.txt"]; leaked {
			t.Fatalf("%s: open-only unread.txt leaked into reads", label)
		}
		for i := range 20 {
			name := fmt.Sprintf("f%02d.txt", i)
			r, ok := readByPath[name]
			if !ok {
				t.Fatalf("%s: missing expected read target %q (got %d reads)", label, name, len(readByPath))
			}
			if i == 0 && r.BytesDelivered <= int64(len(strings.Repeat("line\n", 10))) {
				t.Fatalf("%s: repeated f00.txt bytes_delivered = %d, want > single read", label, r.BytesDelivered)
			}
		}
		changed := make(map[string]bool, len(rec.Changes))
		for _, ch := range rec.Changes {
			changed[ch.Target.RelPath] = true
		}
		if !changed["out1.txt"] || !changed["out2.txt"] {
			t.Fatalf("%s: changes = %v, want out1.txt and out2.txt", label, changed)
		}
	}
	before, beforeRev, err := store.LoadPythonReceipt(ctx, out.PythonReceiptID)
	testutil.FailErr(t, "A18 load before restart", err)
	verifyReceipt("A18 before restart", before)
	// Close and reopen SQLite DB to verify restart durability.
	testutil.FailErr(t, "close db", conn.Close())
	reopened := testdbfixture.OpenPath(t, dbPath)
	after, afterRev, err := pythonevidence.NewSQLReceiptStore(reopened).LoadPythonReceipt(ctx, out.PythonReceiptID)
	testutil.FailErr(t, "A18 load after restart", err)
	verifyReceipt("A18 after restart", after)
	if afterRev != beforeRev {
		t.Fatalf("A18 after restart: rev=%q want %q", afterRev, beforeRev)
	}
}

type bumpingConflictEditor struct {
	tools.EditorDocuments
	inner *acceptanceEditorStub
	key   string
}

func (b *bumpingConflictEditor) OpenDocument(ctx context.Context, projectID string, branch sourcebranch.ID, rootID, relPath string) (tools.EditorDocumentText, bool, error) {
	return b.inner.OpenDocument(ctx, projectID, branch, rootID, relPath)
}

func (b *bumpingConflictEditor) ApplyAgentEdit(ctx context.Context, projectID string, edit tools.EditorDocumentEdit) (tools.EditorDocumentApplied, error) {
	b.inner.mu.Lock()
	if d, ok := b.inner.docs[b.key]; ok {
		d.Revision++
		b.inner.docs[b.key] = d
	}
	b.inner.mu.Unlock()
	return b.inner.ApplyAgentEdit(ctx, projectID, edit)
}

func (b *bumpingConflictEditor) FreezeAgentReads(projectID, sessionID string) map[string]documentcore.ReadBasis {
	return b.inner.FreezeAgentReads(projectID, sessionID)
}
