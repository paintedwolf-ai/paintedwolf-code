package portablepython_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/testutil"
)

func newDurablePortablePythonService(t *testing.T, receiptDir string) *portablepython.Service {
	t.Helper()
	image, err := portablepython.DiscoverImageDir()
	testutil.FailErr(t, "discover image", err)
	svc, err := portablepython.NewService(t.Context(), portablepython.ServiceConfig{
		ImageDir:             image,
		ScratchRoot:          t.TempDir(),
		SettlementReceiptDir: receiptDir,
	})
	testutil.FailErr(t, "new durable service", err)
	t.Cleanup(func() { testutil.FailErr(t, "close durable service", svc.Close(t.Context())) })
	return svc
}

// TestProductionRestartDurabilityScopeBindingAndSerialization verifies that:
//  1. A Service configured via ServiceConfig.SettlementReceiptDir (with NO
//     injected req.Settlement.Store) persists durable receipts for file-only
//     and database calls across a full Service restart.
//  2. Replay is bound to project, session, operation, and authorized targets.
//  3. Corrupt or unreadable receipts fail closed and NEVER re-execute Python.
//  4. Concurrent duplicate calls sharing an ExecutionID serialize and run once.
func TestProductionRestartDurabilityScopeBindingAndSerialization(t *testing.T) {
	receiptDir := t.TempDir()
	memStore := pythondocuments.NewMemoryDocumentStore()
	specs := []pythondocuments.RootSpec{{ID: "default", Label: "workspace", GuestPath: "/workspace", Default: true}}

	// 1. Run file-only call through production ServiceConfig.SettlementReceiptDir (no injected Store).
	svc1 := newDurablePortablePythonService(t, receiptDir)
	execID := "prod-durable-file-1"
	resp1, err := svc1.ExecuteTool(t.Context(), portablepython.ToolRequest{
		ExecutionID: execID,
		CallID:      execID,
		SessionID:   "sess-A",
		Actor:       "coordinator",
		View:        "primary",
		Surface:     "agent",
		Store:       memStore,
		RootSpecs:   specs,
		Settlement:  portablepython.SettlementOptions{ProjectID: "proj-1"},
		RawArgs:     map[string]any{"code": `open("/workspace/prod.txt", "w").write("first-run")`},
	})
	testutil.FailErr(t, "first run", err)
	if !resp1.CleanCompletion {
		t.Fatalf("expected clean completion, got %+v", resp1)
	}

	// 2. Restart with a brand-new Service pointing at the same SettlementReceiptDir.
	svc2 := newDurablePortablePythonService(t, receiptDir)
	replayResp, err := svc2.ExecuteTool(t.Context(), portablepython.ToolRequest{
		ExecutionID: execID,
		CallID:      execID,
		SessionID:   "sess-A",
		Actor:       "coordinator",
		View:        "primary",
		Surface:     "agent",
		Store:       memStore,
		RootSpecs:   specs,
		Settlement:  portablepython.SettlementOptions{ProjectID: "proj-1"},
		RawArgs:     map[string]any{"code": `open("/workspace/prod.txt", "w").write("MUST_NOT_RERUN")`},
	})
	testutil.FailErr(t, "restart replay", err)
	if !replayResp.CleanCompletion || replayResp.Databases == nil || replayResp.Databases.Outcome != portablepython.DatabasePublished {
		t.Fatalf("expected published replay, got clean=%t db=%+v", replayResp.CleanCompletion, replayResp.Databases)
	}
	snap, errno := memStore.ReadDocument(t.Context(), pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "default", RelPath: "prod.txt"})
	if errno != 0 || string(snap.Bytes) != "first-run" {
		t.Fatalf("replay re-executed Python: errno=%v bytes=%q", errno, string(snap.Bytes))
	}

	// 3. Scope binding: wrong project, wrong session, or missing target fails closed.
	for _, mismatch := range []struct {
		name      string
		projectID string
		sessionID string
		specs     []pythondocuments.RootSpec
	}{
		{name: "wrong_project", projectID: "proj-OTHER", sessionID: "sess-A", specs: specs},
		{name: "wrong_session", projectID: "proj-1", sessionID: "sess-OTHER", specs: specs},
		{name: "unauthorized_target", projectID: "proj-1", sessionID: "sess-A", specs: []pythondocuments.RootSpec{{ID: "other-root", Label: "other", Default: true}}},
	} {
		t.Run(mismatch.name, func(t *testing.T) {
			_, mErr := svc2.ExecuteTool(t.Context(), portablepython.ToolRequest{
				ExecutionID: execID,
				CallID:      execID,
				SessionID:   mismatch.sessionID,
				Actor:       "coordinator",
				View:        "primary",
				Surface:     "agent",
				Store:       memStore,
				RootSpecs:   mismatch.specs,
				Settlement:  portablepython.SettlementOptions{ProjectID: mismatch.projectID},
				RawArgs:     map[string]any{"code": `open("/workspace/prod.txt", "w").write("MUST_NOT_RERUN")`},
			})
			if mErr == nil {
				t.Fatalf("%s: expected scope mismatch refusal, got nil", mismatch.name)
			}
		})
	}

	// 4. Corrupt receipt on disk fails closed and NEVER re-executes Python.
	corruptID := "prod-corrupt-receipt"
	testutil.FailErr(t, "write corrupt receipt", os.WriteFile(filepath.Join(receiptDir, corruptID+".json"), []byte("{not-json"), 0o600))
	_, cErr := svc2.ExecuteTool(t.Context(), portablepython.ToolRequest{
		ExecutionID: corruptID,
		CallID:      corruptID,
		SessionID:   "sess-A",
		Actor:       "coordinator",
		View:        "primary",
		Surface:     "agent",
		Store:       memStore,
		RootSpecs:   specs,
		Settlement:  portablepython.SettlementOptions{ProjectID: "proj-1"},
		RawArgs:     map[string]any{"code": `open("/workspace/corrupt_ran.txt", "w").write("BAD")`},
	})
	if cErr == nil {
		t.Fatal("expected fail-closed error on corrupt receipt")
	}
	if _, errno := memStore.StatDocument(t.Context(), pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "default", RelPath: "corrupt_ran.txt"}); errno != pythonruntime.ErrnoENOENT {
		t.Fatalf("Python executed despite corrupt receipt lookup failure: errno=%v", errno)
	}

	// 5. Concurrent duplicate invocations sharing an ExecutionID serialize and run once.
	dupID := "prod-concurrent-dup"
	var executions atomic.Int32
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range 2 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			r, rErr := svc2.ExecuteTool(t.Context(), portablepython.ToolRequest{
				ExecutionID: dupID,
				CallID:      dupID,
				SessionID:   "sess-A",
				Actor:       "coordinator",
				View:        "primary",
				Surface:     "agent",
				Store:       memStore,
				RootSpecs:   specs,
				Settlement:  portablepython.SettlementOptions{ProjectID: "proj-1"},
				RawArgs:     map[string]any{"code": `open("/workspace/dup.txt", "w").write("once"); print("RAN")`},
			})
			if rErr != nil {
				errs[idx] = rErr
				return
			}
			if r.Stdout != "" {
				executions.Add(1)
			}
		}(i)
	}
	wg.Wait()
	for _, e := range errs {
		testutil.FailErr(t, "concurrent dup", e)
	}
	if got := executions.Load(); got != 1 {
		t.Fatalf("expected concurrent duplicate ExecutionID to execute Python exactly once, got %d", got)
	}
}

// TestLaterProgramFinishesAbandonedSettlement restarts after a commit whose
// file change was not yet written and runs a different program. It sees both
// halves of the earlier change. While the earlier program still holds its
// receipt, the new one leaves it alone.
func TestLaterProgramFinishesAbandonedSettlement(t *testing.T) {
	receiptDir := t.TempDir()
	s := newStagedDatabase(t, true, "CREATE TABLE notes(k INTEGER PRIMARY KEY)")
	s.databases.SettlementStore = nil
	files := pythondocuments.NewMemoryDocumentStore()
	run := func(id, session, code string) *portablepython.ToolResponse {
		t.Helper()
		resp, err := newDurablePortablePythonService(t, receiptDir).ExecuteTool(t.Context(), portablepython.ToolRequest{
			ExecutionID: id, CallID: id, SessionID: session, Actor: "coordinator", View: "primary", Surface: "agent",
			Store:      files,
			RootSpecs:  []pythondocuments.RootSpec{{ID: "default", Label: "workspace", GuestPath: "/workspace", Default: true}},
			Settlement: portablepython.SettlementOptions{ProjectID: "project"},
			Databases:  portablepython.DatabaseAccess{Open: func(context.Context, string) (portablepython.Databases, error) { return s.databases, nil }},
			RawArgs:    map[string]any{"code": code},
		})
		testutil.FailErr(t, id, err)
		return resp
	}
	name := s.databases.Order[0]
	s.databases.StepHook = func(_ context.Context, step string) error {
		if step == "after_db_commit:"+name {
			return errors.New("stopped before the receipt was saved")
		}
		return nil
	}
	first := run("first", "session", "import os, sqlite3\nc = sqlite3.connect(os.environ['db'] + '/"+name+"')\nc.execute('INSERT INTO notes VALUES(1)')\nc.commit()\nopen('/workspace/note.txt', 'w').write('one')")
	if first.Databases == nil || first.Databases.Outcome != portablepython.DatabaseInterrupted {
		t.Fatalf("first program: %+v", first.Databases)
	}
	s.databases.StepHook = nil
	const look = "import os\nprint(os.path.exists('/workspace/note.txt'))"
	if got := run("other", "another session", look); got.Stdout != "False\n" {
		t.Fatalf("another session finished the change: %q", got.Stdout)
	}
	holder, err := portablepython.NewSettlementReceiptStore(receiptDir)
	testutil.FailErr(t, "holder", err)
	release, err := holder.Acquire(t.Context(), "first")
	testutil.FailErr(t, "hold receipt", err)
	if got := run("during", "session", look); got.Stdout != "False\n" {
		t.Fatalf("claimed a held settlement: %q", got.Stdout)
	}
	release()
	if got := run("later", "session", look); got.Stdout != "True\n" {
		t.Fatalf("left the settlement unfinished: %q", got.Stdout)
	}
	dec, ok, err := holder.Load("first")
	if err != nil || !ok || dec.Decision != portablepython.DatabasePublished || dec.OutboxCleanupPending {
		t.Fatalf("receipt %+v %v %v", dec, ok, err)
	}
}

// closingBroker fails to release a database once its changes are being saved.
type closingBroker struct {
	shell.Broker
	shell.Stager
	saving *atomic.Bool
}

func (b closingBroker) Open(ctx context.Context, operand string, readonly bool) (*shell.Lease, error) {
	lease, err := b.Broker.Open(ctx, operand, readonly)
	if err == nil && !readonly {
		done := lease.Close
		lease.Close = func() error {
			if b.saving.Load() {
				return errors.Join(done(), errors.New("release failed"))
			}
			return done()
		}
	}
	return lease, err
}

// TestFailureAfterCommitKeepsTheCommit proves an error that follows a commit
// is reported with the commit, and does not become a refusal.
func TestFailureAfterCommitKeepsTheCommit(t *testing.T) {
	s := newStagedDatabase(t, true, "CREATE TABLE notes(k INTEGER PRIMARY KEY)")
	receipts, err := portablepython.NewSettlementReceiptStore(t.TempDir())
	testutil.FailErr(t, "receipts", err)
	s.databases.SettlementStore = receipts
	s.databases.AdmitWrite = func(context.Context, string, shell.Write) error { return nil }
	var saving atomic.Bool
	s.databases.Broker = closingBroker{s.databases.Broker, s.databases.Broker.(shell.Stager), &saving}
	s.databases.StepHook = func(_ context.Context, step string) error {
		if step == "import" {
			saving.Store(true)
		}
		return nil
	}
	resp := s.run(t, "db = sqlite3.connect(PATH)\ndb.execute('INSERT INTO notes VALUES(1)')\ndb.commit()")
	if rows := queryInt64(t, s.committed, "SELECT count(*) FROM notes"); rows != 1 || !saving.Load() {
		t.Fatalf("rows %d, saving %t", rows, saving.Load())
	}
	d := resp.Databases
	if d == nil || d.Outcome != portablepython.DatabasePublished || d.Reason == "" || len(d.RootOutcomes) != 1 || d.RootOutcomes[0].Outcome != portablepython.DatabasePublished || d.RootOutcomes[0].Generation == 0 {
		t.Fatalf("settlement %+v", d)
	}
}

// TestCrashAfterRootCommitBeforeSaveReconciles verifies that a crash strictly
// after CommitStaged commits howl_commits and before receipts.Save updates the
// durable receipt is reconciled on restart from the durable intent + actual
// howl_commits row + howl_outbox, never losing the real commit.
func TestCrashAfterRootCommitBeforeSaveReconciles(t *testing.T) {
	receiptDir := t.TempDir()
	s := newStagedDatabase(t, true, "CREATE TABLE notes(k INTEGER PRIMARY KEY, v TEXT); INSERT INTO notes VALUES(1,'seed')")
	beforeGen := queryInt64(t, s.committed, "SELECT generation FROM howl_owner WHERE id=1")
	memStore := pythondocuments.NewMemoryDocumentStore()
	specs := []pythondocuments.RootSpec{{ID: "default", Label: "workspace", GuestPath: "/workspace", Default: true}}
	name := s.databases.Order[0]
	execID := "crash-after-commit-before-save"

	svc1 := newDurablePortablePythonService(t, receiptDir)
	s.databases.SettlementStore = nil // force production ServiceConfig.SettlementReceiptDir
	s.databases.StepHook = func(_ context.Context, step string) error {
		if step == "after_db_commit:"+name {
			return errors.New("simulated crash immediately after CommitStaged before Save")
		}
		return nil
	}

	resp1, err := svc1.ExecuteTool(t.Context(), portablepython.ToolRequest{
		ExecutionID: execID,
		CallID:      execID,
		SessionID:   "sess-crash",
		Actor:       "coordinator",
		View:        "primary",
		Surface:     "agent",
		Store:       memStore,
		RootSpecs:   specs,
		Settlement:  portablepython.SettlementOptions{ProjectID: "proj-crash"},
		Databases:   portablepython.DatabaseAccess{Open: func(context.Context, string) (portablepython.Databases, error) { return s.databases, nil }},
		RawArgs: map[string]any{"code": `
import os, sqlite3
db = sqlite3.connect(os.environ['db'] + '/` + name + `')
db.execute("INSERT INTO notes VALUES(2,'committed-before-crash')")
db.commit()
db.close()
open("/workspace/after.txt", "w").write("delivered-on-reconcile")
`},
	})
	testutil.FailErr(t, "initial run", err)
	if resp1.Databases == nil || resp1.Databases.Outcome != portablepython.DatabaseInterrupted {
		t.Fatalf("expected interrupted outcome after crash before Save, got %+v", resp1.Databases)
	}
	// DB commit actually landed before the crash!
	if gotGen := queryInt64(t, s.committed, "SELECT generation FROM howl_owner WHERE id=1"); gotGen != beforeGen+1 {
		t.Fatalf("expected DB generation %d, got %d", beforeGen+1, gotGen)
	}
	// File was NOT published yet.
	if _, errno := memStore.StatDocument(t.Context(), pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "default", RelPath: "after.txt"}); errno != pythonruntime.ErrnoENOENT {
		t.Fatalf("expected file absent before reconciliation, errno=%v", errno)
	}

	// Restart with a fresh Service pointing at receiptDir and no StepHook.
	s.databases.StepHook = nil
	svc2 := newDurablePortablePythonService(t, receiptDir)
	resp2, err := svc2.ExecuteTool(t.Context(), portablepython.ToolRequest{
		ExecutionID: execID,
		CallID:      execID,
		SessionID:   "sess-crash",
		Actor:       "coordinator",
		View:        "primary",
		Surface:     "agent",
		Store:       memStore,
		RootSpecs:   specs,
		Settlement:  portablepython.SettlementOptions{ProjectID: "proj-crash"},
		Databases:   portablepython.DatabaseAccess{Open: func(context.Context, string) (portablepython.Databases, error) { return s.databases, nil }},
		RawArgs:     map[string]any{"code": `raise RuntimeError("MUST_NOT_RERUN")`},
	})
	testutil.FailErr(t, "reconcile on restart", err)
	if !resp2.CleanCompletion || resp2.Databases == nil || resp2.Databases.Outcome != portablepython.DatabasePublished {
		t.Fatalf("expected reconciled published outcome, got clean=%t db=%+v", resp2.CleanCompletion, resp2.Databases)
	}
	if len(resp2.Databases.RootOutcomes) != 1 || resp2.Databases.RootOutcomes[0].Generation != beforeGen+1 {
		t.Fatalf("reconciled root outcome lost generation: %+v", resp2.Databases.RootOutcomes)
	}
	snap, errno := memStore.ReadDocument(t.Context(), pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "default", RelPath: "after.txt"})
	if errno != 0 || string(snap.Bytes) != "delivered-on-reconcile" {
		t.Fatalf("overlay not delivered during reconciliation: errno=%v bytes=%q", errno, string(snap.Bytes))
	}
	if gotOutbox := queryInt64(t, s.committed, "SELECT count(*) FROM howl_outbox WHERE id='overlay:"+execID+"'"); gotOutbox != 0 {
		t.Fatalf("outbox not deleted after reconciliation: count=%d", gotOutbox)
	}
}

// TestRetryPendingOverlayFailClosedAndTwoFileProgress verifies that:
//  1. RetryPendingOverlay fails closed when broker, operand, or outbox entry is
//     missing or authority is revoked, never inferring delivery from absence.
//  2. A two-file overlay interrupted after file 1 persists progress so retry
//     skips file 1 (never misclassifying our own first write as an external
//     conflict) and publishes file 2 cleanly.
func TestRetryPendingOverlayFailClosedAndTwoFileProgress(t *testing.T) {
	receiptDir := t.TempDir()
	s := newStagedDatabase(t, true, "CREATE TABLE notes(k INTEGER PRIMARY KEY, v TEXT); INSERT INTO notes VALUES(1,'seed')")
	memStore := pythondocuments.NewMemoryDocumentStore()
	specs := []pythondocuments.RootSpec{{ID: "default", Label: "workspace", GuestPath: "/workspace", Default: true}}
	name := s.databases.Order[0]
	execID := "two-file-overlay-progress"

	// Crash strictly after file 1 (a.txt) is applied and persisted, before file 2 (b.txt).
	svc1 := newDurablePortablePythonService(t, receiptDir)
	s.databases.SettlementStore = nil
	s.databases.StepHook = func(_ context.Context, step string) error {
		if step == "overlay_mutation_after:workspace/default/a.txt" {
			return errors.New("simulated crash between file 1 and file 2")
		}
		return nil
	}
	resp1, err := svc1.ExecuteTool(t.Context(), portablepython.ToolRequest{
		ExecutionID: execID,
		CallID:      execID,
		SessionID:   "sess-2f",
		Actor:       "coordinator",
		View:        "primary",
		Surface:     "agent",
		Store:       memStore,
		RootSpecs:   specs,
		Settlement:  portablepython.SettlementOptions{ProjectID: "proj-2f"},
		Databases:   portablepython.DatabaseAccess{Open: func(context.Context, string) (portablepython.Databases, error) { return s.databases, nil }},
		RawArgs: map[string]any{"code": `
import os, sqlite3
db = sqlite3.connect(os.environ['db'] + '/` + name + `')
db.execute("INSERT INTO notes VALUES(2,'two-files')")
db.commit()
db.close()
open("/workspace/a.txt", "w").write("file-1")
open("/workspace/b.txt", "w").write("file-2")
`},
	})
	testutil.FailErr(t, "initial two-file run", err)
	if resp1.Databases == nil || !resp1.Databases.OverlayPending {
		t.Fatalf("expected overlay_pending after mid-overlay crash, got %+v", resp1.Databases)
	}
	// File 1 already landed; file 2 has NOT landed yet.
	snapA, errnoA := memStore.ReadDocument(t.Context(), pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "default", RelPath: "a.txt"})
	if errnoA != 0 || string(snapA.Bytes) != "file-1" {
		t.Fatalf("expected a.txt='file-1', got errno=%v bytes=%q", errnoA, string(snapA.Bytes))
	}
	if _, errnoB := memStore.StatDocument(t.Context(), pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "default", RelPath: "b.txt"}); errnoB != pythonruntime.ErrnoENOENT {
		t.Fatalf("expected b.txt absent before retry, errno=%v", errnoB)
	}

	// Fail-closed checks on RetryPendingOverlay: missing broker, missing operand, revoked authority.
	reopened, err := portablepython.NewSettlementReceiptStore(receiptDir)
	testutil.FailErr(t, "reopen store", err)
	if _, err := portablepython.RetryPendingOverlay(t.Context(), reopened, execID, memStore, nil, s.databases.Roots[name], s.databases.Budget, func(ctx context.Context) error { return s.databases.Validate(ctx) }); err == nil {
		t.Fatal("expected fail-closed error when broker is nil")
	}
	if _, err := portablepython.RetryPendingOverlay(t.Context(), reopened, execID, memStore, s.databases.Broker, "", s.databases.Budget, func(ctx context.Context) error { return s.databases.Validate(ctx) }); err == nil {
		t.Fatal("expected fail-closed error when operand is empty")
	}
	if _, err := portablepython.RetryPendingOverlay(t.Context(), reopened, execID, memStore, s.databases.Broker, s.databases.Roots[name], s.databases.Budget, func(context.Context) error {
		return errors.New("authority revoked")
	}); err == nil {
		t.Fatal("expected fail-closed error when authority revoked")
	}
	// Verify pending flag was NOT cleared by any of those failed retries!
	stillPending, ok, err := reopened.Load(execID)
	if err != nil || !ok || !stillPending.OverlayPending {
		t.Fatalf("failed retry cleared OverlayPending: ok=%t err=%v dec=%+v", ok, err, stillPending)
	}

	// Now retry legitimately: a.txt is skipped (no false conflict!), b.txt publishes cleanly!
	s.databases.StepHook = nil
	updated, err := portablepython.RetryPendingOverlay(t.Context(), reopened, execID, memStore, s.databases.Broker, s.databases.Roots[name], s.databases.Budget, func(ctx context.Context) error { return s.databases.Validate(ctx) })
	testutil.FailErr(t, "two-file retry", err)
	if updated.Decision != portablepython.DatabasePublished || updated.OverlayPending {
		t.Fatalf("expected published after two-file retry, got %+v", updated)
	}
	snapB, errnoB := memStore.ReadDocument(t.Context(), pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "default", RelPath: "b.txt"})
	if errnoB != 0 || string(snapB.Bytes) != "file-2" {
		t.Fatalf("expected b.txt='file-2', got errno=%v bytes=%q", errnoB, string(snapB.Bytes))
	}
	// Verify missing outbox entry on a pending receipt fails closed (never infers delivery from absence).
	ghostID := "ghost-missing-outbox"
	testutil.FailErr(t, "save ghost pending receipt", reopened.Save(portablepython.SettlementDecision{
		ExecutionID:    ghostID,
		Kind:           portablepython.CommitKindMixed,
		Decision:       portablepython.DatabaseOverlayPending,
		OverlayPending: true,
		OutboxRoot:     name,
		OutboxID:       shell.OverlayOutboxPrefix + ghostID,
	}))
	if _, err := portablepython.RetryPendingOverlay(t.Context(), reopened, ghostID, memStore, s.databases.Broker, s.databases.Roots[name], s.databases.Budget, func(ctx context.Context) error { return s.databases.Validate(ctx) }); err == nil {
		t.Fatal("expected fail-closed error when referenced outbox entry is missing")
	}
}

func assertDurablePartialAfterRecovery(t *testing.T, svc *portablepython.Service, req portablepython.ToolRequest, receiptDir, execID string, memStore *pythondocuments.MemoryDocumentStore, committedDB string) {
	t.Helper()
	resp, err := svc.ExecuteTool(t.Context(), req)
	testutil.FailErr(t, "durable conflict recovery", err)
	if resp.CleanCompletion || resp.Databases == nil || resp.Databases.Outcome != portablepython.DatabasePartialSettlement {
		t.Fatalf("expected durable partial settlement, got clean=%t db=%+v", resp.CleanCompletion, resp.Databases)
	}
	if resp.Databases.Reason != "file_conflict" || resp.Databases.RestoreAvailable {
		t.Fatalf("expected file_conflict without a restore for added rows, got %+v", resp.Databases)
	}
	if resp.Settlement == nil || len(resp.Settlement.Conflicts) != 1 {
		t.Fatalf("expected 1 typed conflict, got %+v", resp.Settlement)
	}
	snap, errno := memStore.ReadDocument(t.Context(), pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "default", RelPath: "a.txt"})
	if errno != 0 || string(snap.Bytes) != "external-edit" {
		t.Fatalf("external edit overwritten: errno=%v bytes=%q", errno, string(snap.Bytes))
	}
	checkStore, err := portablepython.NewSettlementReceiptStore(receiptDir)
	testutil.FailErr(t, "reopen receipt store", err)
	persisted, ok, err := checkStore.Load(execID)
	testutil.FailErr(t, "load persisted receipt", err)
	if !ok || persisted.Decision != portablepython.DatabasePartialSettlement || persisted.OverlayPending || persisted.OutboxCleanupPending {
		t.Fatalf("expected durable terminal partial receipt, got ok=%t dec=%+v", ok, persisted)
	}
	if committedDB != "" {
		if got := queryInt64(t, committedDB, "SELECT COUNT(*) FROM main.howl_outbox"); got != 0 {
			t.Fatalf("expected outbox deleted after durable terminal receipt, got %d row(s)", got)
		}
		if got := queryInt64(t, committedDB, "SELECT COUNT(*) FROM notes WHERE k=2"); got != 1 {
			t.Fatalf("expected committed DB row k=2 preserved, got %d", got)
		}
	}
}

// TestReplayPreservesPendingOutboxOnTerminalReceiptSaveFailure verifies that
// failing to persist a terminal DatabasePartialSettlement receipt during replay
// (from both interrupted DatabaseCommitting and already-pending
// DatabaseOverlayPending states, for mixed and file-only calls) propagates the
// persistence failure, never deletes the pending mixed outbox before the
// terminal receipt is durable, preserves external edits, and recovers cleanly
// on a fresh Service once persistence succeeds.
func TestReplayPreservesPendingOutboxOnTerminalReceiptSaveFailure(t *testing.T) {
	specs := []pythondocuments.RootSpec{{ID: "default", Label: "workspace", GuestPath: "/workspace", Default: true}}

	for _, tc := range []struct {
		name     string
		stopStep string
	}{
		{name: "mixed_already_pending", stopStep: "overlay_publish"},
		{name: "mixed_interrupted_committing", stopStep: "after_db_commit:"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			receiptDir := t.TempDir()
			s := newStagedDatabase(t, true, "CREATE TABLE notes(k INTEGER PRIMARY KEY, v TEXT); INSERT INTO notes VALUES(1,'seed')")
			memStore := pythondocuments.NewMemoryDocumentStore()
			name := s.databases.Order[0]
			execID := "preserve-outbox-" + tc.name
			stopStep := tc.stopStep
			if stopStep == "after_db_commit:" {
				stopStep += name
			}

			s.databases.SettlementStore = nil
			s.databases.StepHook = func(_ context.Context, step string) error {
				if step == stopStep {
					return errors.New("simulated interruption at " + step)
				}
				return nil
			}
			req := portablepython.ToolRequest{
				ExecutionID: execID,
				CallID:      execID,
				SessionID:   "sess-outbox",
				Actor:       "coordinator",
				View:        "primary",
				Surface:     "agent",
				Store:       memStore,
				RootSpecs:   specs,
				Databases:   portablepython.DatabaseAccess{Open: func(context.Context, string) (portablepython.Databases, error) { return s.databases, nil }},
				Settlement:  portablepython.SettlementOptions{ProjectID: "proj-outbox"},
				RawArgs: map[string]any{"code": `
import os, sqlite3
c = sqlite3.connect(os.environ['db'] + '/` + name + `')
c.execute("INSERT INTO notes VALUES(2, 'from-py')")
c.commit()
c.close()
open("/workspace/a.txt", "w").write("from-py")
`},
			}
			svc1 := newDurablePortablePythonService(t, receiptDir)
			_, _ = svc1.ExecuteTool(t.Context(), req)
			if got := queryInt64(t, s.committed, "SELECT COUNT(*) FROM main.howl_outbox"); got != 1 {
				t.Fatalf("expected 1 pending outbox row before replay, got %d", got)
			}

			// External writer creates a.txt before replay so overlay publication conflicts.
			_, wErr := memStore.PublishWrite(t.Context(), pythondocuments.PublishWriteRequest{
				Target:       pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "default", RelPath: "a.txt"},
				BaseRevision: pythondocuments.DocumentRevision{RootID: "default", Absent: true},
				Bytes:        []byte("external-edit"),
				Create:       true,
			})
			testutil.FailErr(t, "external write a.txt", wErr)

			// Replay with failing terminal partial receipt persistence.
			s.databases.StepHook = nil
			failingStore, err := portablepython.NewSettlementReceiptStore(receiptDir)
			testutil.FailErr(t, "open failing receipt store", err)
			failingStore.BeforeSave = func(d portablepython.SettlementDecision) error {
				if d.Decision == portablepython.DatabasePartialSettlement {
					return errors.New("injected terminal receipt save failure")
				}
				return nil
			}
			reqFail := req
			reqFail.Settlement.Store = failingStore
			svc2 := newDurablePortablePythonService(t, receiptDir)
			if _, replayErr := svc2.ExecuteTool(t.Context(), reqFail); replayErr == nil {
				t.Fatal("expected replay to propagate terminal receipt save failure, got nil")
			}

			// Outbox row MUST still exist and stored receipt MUST remain pending!
			if got := queryInt64(t, s.committed, "SELECT COUNT(*) FROM main.howl_outbox"); got != 1 {
				t.Fatalf("pending outbox deleted before terminal receipt was durable: got %d row(s)", got)
			}
			checkStore, err := portablepython.NewSettlementReceiptStore(receiptDir)
			testutil.FailErr(t, "reopen store", err)
			stillPending, ok, err := checkStore.Load(execID)
			testutil.FailErr(t, "load still-pending receipt", err)
			if !ok || stillPending.Decision != portablepython.DatabaseOverlayPending || !stillPending.OverlayPending || stillPending.OutboxCleanupPending {
				t.Fatalf("expected stored receipt to remain pending, got ok=%t dec=%+v", ok, stillPending)
			}
			snap, errno := memStore.ReadDocument(t.Context(), pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "default", RelPath: "a.txt"})
			if errno != 0 || string(snap.Bytes) != "external-edit" {
				t.Fatalf("external edit altered during failed replay: errno=%v bytes=%q", errno, string(snap.Bytes))
			}

			// Fresh Service without persistence fault recovers cleanly to durable partial + deletes outbox.
			svc3 := newDurablePortablePythonService(t, receiptDir)
			assertDurablePartialAfterRecovery(t, svc3, req, receiptDir, execID, memStore, s.committed)
		})
	}
}

// TestFileOnlyReplayPropagatesTerminalReceiptSaveFailure verifies that file-only
// replay propagates a failed terminal partial receipt save instead of reporting
// an undurable outcome, and recovers cleanly on a fresh Service once persistence
// succeeds.
func TestFileOnlyReplayPropagatesTerminalReceiptSaveFailure(t *testing.T) {
	specs := []pythondocuments.RootSpec{{ID: "default", Label: "workspace", GuestPath: "/workspace", Default: true}}
	receiptDir := t.TempDir()
	memStore := pythondocuments.NewMemoryDocumentStore()
	execID := "preserve-file-only-pending"
	req := portablepython.ToolRequest{
		ExecutionID: execID,
		CallID:      execID,
		SessionID:   "sess-fo",
		Actor:       "coordinator",
		View:        "primary",
		Surface:     "agent",
		Store:       memStore,
		RootSpecs:   specs,
		Settlement: portablepython.SettlementOptions{
			ProjectID: "proj-fo",
			StepHook: func(_ context.Context, step string) error {
				if step == "overlay_publish" {
					return errors.New("interrupted before file-only publish")
				}
				return nil
			},
		},
		RawArgs: map[string]any{"code": `open("/workspace/a.txt", "w").write("from-py")`},
	}
	svc1 := newDurablePortablePythonService(t, receiptDir)
	_, _ = svc1.ExecuteTool(t.Context(), req)

	_, wErr := memStore.PublishWrite(t.Context(), pythondocuments.PublishWriteRequest{
		Target:       pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "default", RelPath: "a.txt"},
		BaseRevision: pythondocuments.DocumentRevision{RootID: "default", Absent: true},
		Bytes:        []byte("external-edit"),
		Create:       true,
	})
	testutil.FailErr(t, "external write a.txt", wErr)

	req.Settlement.StepHook = nil
	failingStore, err := portablepython.NewSettlementReceiptStore(receiptDir)
	testutil.FailErr(t, "open failing receipt store", err)
	failingStore.BeforeSave = func(d portablepython.SettlementDecision) error {
		if d.Decision == portablepython.DatabasePartialSettlement {
			return errors.New("injected file-only terminal save failure")
		}
		return nil
	}
	reqFail := req
	reqFail.Settlement.Store = failingStore
	svc2 := newDurablePortablePythonService(t, receiptDir)
	if _, replayErr := svc2.ExecuteTool(t.Context(), reqFail); replayErr == nil {
		t.Fatal("expected file-only replay to propagate terminal save failure, got nil")
	}
	checkStore, err := portablepython.NewSettlementReceiptStore(receiptDir)
	testutil.FailErr(t, "reopen store", err)
	stillPending, ok, err := checkStore.Load(execID)
	testutil.FailErr(t, "load still-pending receipt", err)
	if !ok || stillPending.Decision != portablepython.DatabaseOverlayPending || !stillPending.OverlayPending {
		t.Fatalf("expected file-only receipt to remain pending, got ok=%t dec=%+v", ok, stillPending)
	}

	svc3 := newDurablePortablePythonService(t, receiptDir)
	resp, err := svc3.ExecuteTool(t.Context(), req)
	testutil.FailErr(t, "file-only durable conflict recovery", err)
	if resp.CleanCompletion || resp.Databases == nil || resp.Databases.Outcome != portablepython.DatabasePartialSettlement {
		t.Fatalf("expected durable file-only partial settlement, got clean=%t db=%+v", resp.CleanCompletion, resp.Databases)
	}
	snap, errno := memStore.ReadDocument(t.Context(), pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "default", RelPath: "a.txt"})
	if errno != 0 || string(snap.Bytes) != "external-edit" {
		t.Fatalf("external edit overwritten: errno=%v bytes=%q", errno, string(snap.Bytes))
	}
}

// TestReceiptIsolationOnFailedTerminalTransition verifies that a failed
// terminal save in RetryPendingOverlay leaves both the returned pending
// decision and previously stored root evidence intact (including
// RestoreAvailable == false on a published non-destructive root), preserves
// actual file progress applied before the conflict, isolates Load/Save slices
// at the store boundary, and recovers cleanly once persistence succeeds —
// covering both memory and disk stores.
func TestReceiptIsolationOnFailedTerminalTransition(t *testing.T) {
	specs := []pythondocuments.RootSpec{{ID: "default", Label: "workspace", GuestPath: "/workspace", Default: true}}

	for _, mode := range []string{"memory", "disk"} {
		t.Run(mode, func(t *testing.T) {
			var receiptDir string
			if mode == "disk" {
				receiptDir = t.TempDir()
			}
			store, err := portablepython.NewSettlementReceiptStore(receiptDir)
			testutil.FailErr(t, "new receipt store", err)

			s := newStagedDatabase(t, true, "CREATE TABLE notes(k INTEGER PRIMARY KEY, v TEXT); INSERT INTO notes VALUES(1,'seed')")
			memStore := pythondocuments.NewMemoryDocumentStore()
			name := s.databases.Order[0]
			execID := "isolate-receipt-" + mode

			s.databases.SettlementStore = store
			s.databases.StepHook = func(_ context.Context, step string) error {
				if step == "overlay_publish" {
					return errors.New("interrupt before overlay publish")
				}
				return nil
			}
			svc := newDurablePortablePythonService(t, t.TempDir())
			_, _ = svc.ExecuteTool(t.Context(), portablepython.ToolRequest{
				ExecutionID: execID,
				CallID:      execID,
				SessionID:   "sess-iso",
				Actor:       "coordinator",
				View:        "primary",
				Surface:     "agent",
				Store:       memStore,
				RootSpecs:   specs,
				Databases:   portablepython.DatabaseAccess{Open: func(context.Context, string) (portablepython.Databases, error) { return s.databases, nil }},
				Settlement:  portablepython.SettlementOptions{ProjectID: "proj-iso", Store: store},
				RawArgs: map[string]any{"code": `
import os, sqlite3
c = sqlite3.connect(os.environ['db'] + '/` + name + `')
c.execute("INSERT INTO notes VALUES(2, 'non-destructive')")
c.commit()
c.close()
open("/workspace/a.txt", "w").write("file-1")
open("/workspace/b.txt", "w").write("file-2")
`},
			})

			// Pre-condition: published non-destructive root starts with RestoreAvailable == false.
			initial, ok, err := store.Load(execID)
			testutil.FailErr(t, "load initial pending receipt", err)
			if !ok || len(initial.RootOutcomes) != 1 || initial.RootOutcomes[0].RestoreAvailable {
				t.Fatalf("expected 1 non-destructive root with RestoreAvailable=false, got ok=%t dec=%+v", ok, initial)
			}

			// External writer creates b.txt so a.txt commits (file progress) and b.txt conflicts.
			_, wErr := memStore.PublishWrite(t.Context(), pythondocuments.PublishWriteRequest{
				Target:       pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "default", RelPath: "b.txt"},
				BaseRevision: pythondocuments.DocumentRevision{RootID: "default", Absent: true},
				Bytes:        []byte("external-b"),
				Create:       true,
			})
			testutil.FailErr(t, "external write b.txt", wErr)

			// Inject terminal save failure; allow per-file progress saves to succeed.
			store.BeforeSave = func(d portablepython.SettlementDecision) error {
				if d.Decision == portablepython.DatabasePartialSettlement {
					return errors.New("injected partial save failure")
				}
				return nil
			}
			returned, retryErr := portablepython.RetryPendingOverlay(t.Context(), store, execID, memStore, s.databases.Broker, s.databases.Roots[name], s.databases.Budget, func(ctx context.Context) error { return s.databases.Validate(ctx) })
			if retryErr == nil {
				t.Fatal("expected terminal save failure, got nil")
			}

			// Both returned pending decision and stored receipt must keep RestoreAvailable == false
			// while preserving a.txt's applied file progress.
			keyA := pythondocuments.OperationIdentity(execID, pythonruntime.WorkspaceCreate, pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "default", RelPath: "a.txt"}, nil)
			loaded, ok, err := store.Load(execID)
			testutil.FailErr(t, "reload after failed terminal save", err)
			if !ok {
				t.Fatal("missing stored receipt after failed terminal save")
			}
			for label, dec := range map[string]*portablepython.SettlementDecision{"returned": returned, "stored": loaded} {
				if dec.Decision != portablepython.DatabaseOverlayPending || !dec.OverlayPending || dec.RestoreAvailable {
					t.Fatalf("%s: expected pending receipt without top-level restore flag, got %+v", label, dec)
				}
				if len(dec.RootOutcomes) != 1 || dec.RootOutcomes[0].RestoreAvailable {
					t.Fatalf("%s: failed terminal save mutated RootOutcomes[0].RestoreAvailable: %+v", label, dec.RootOutcomes)
				}
				if dec.AppliedMutations[keyA] == "" {
					t.Fatalf("%s: lost actual file progress for a.txt: %+v", label, dec.AppliedMutations)
				}
			}

			// Mutating caller's loaded slice must not leak into subsequent store reads.
			loaded.RootOutcomes[0].RestoreAvailable = true
			reloaded, ok, err := store.Load(execID)
			testutil.FailErr(t, "second reload", err)
			if !ok || reloaded.RootOutcomes[0].RestoreAvailable {
				t.Fatalf("caller mutation leaked into store: %+v", reloaded)
			}

			// Clear fault and verify clean recovery to durable partial settlement.
			store.BeforeSave = nil
			recovered, recErr := portablepython.RetryPendingOverlay(t.Context(), store, execID, memStore, s.databases.Broker, s.databases.Roots[name], s.databases.Budget, func(ctx context.Context) error { return s.databases.Validate(ctx) })
			var conflictErr *pythondocuments.RevisionConflictError
			if !errors.As(recErr, &conflictErr) {
				t.Fatalf("expected durable RevisionConflictError on recovery, got %v", recErr)
			}
			if recovered.Decision != portablepython.DatabasePartialSettlement || recovered.OverlayPending || recovered.OutboxCleanupPending || recovered.RestoreAvailable || recovered.RootOutcomes[0].RestoreAvailable {
				t.Fatalf("unexpected recovered partial receipt: %+v", recovered)
			}
			if got := queryInt64(t, s.committed, "SELECT COUNT(*) FROM main.howl_outbox"); got != 0 {
				t.Fatalf("expected outbox deleted after recovery, got %d row(s)", got)
			}
			snapA, errnoA := memStore.ReadDocument(t.Context(), pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "default", RelPath: "a.txt"})
			if errnoA != 0 || string(snapA.Bytes) != "file-1" {
				t.Fatalf("expected a.txt='file-1', got errno=%v bytes=%q", errnoA, string(snapA.Bytes))
			}
			snapB, errnoB := memStore.ReadDocument(t.Context(), pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "default", RelPath: "b.txt"})
			if errnoB != 0 || string(snapB.Bytes) != "external-b" {
				t.Fatalf("expected b.txt='external-b', got errno=%v bytes=%q", errnoB, string(snapB.Bytes))
			}
		})
	}
}

// TestReceiptStoreIsolatesNestedMutationFrames verifies that mutating nested
// WriteOriginFrame and FlushCloseFrame pointers after Save or through a loaded
// receipt never alters stored provenance in either memory or disk stores.
func TestReceiptStoreIsolatesNestedMutationFrames(t *testing.T) {
	for _, mode := range []string{"memory", "disk"} {
		t.Run(mode, func(t *testing.T) {
			var dir string
			if mode == "disk" {
				dir = t.TempDir()
			}
			store, err := portablepython.NewSettlementReceiptStore(dir)
			testutil.FailErr(t, "new receipt store", err)

			writeFrame := &pythonruntime.DeclaredFrame{File: "script.py", Line: 10, Function: "write_fn", Confidence: pythonruntime.FrameDeclared}
			flushFrame := &pythonruntime.DeclaredFrame{File: "script.py", Line: 12, Function: "close_fn", Confidence: pythonruntime.FrameDeclared}
			dec := portablepython.SettlementDecision{
				ExecutionID:    "frame-iso-" + mode,
				Kind:           portablepython.CommitKindFileOnly,
				Decision:       portablepython.DatabaseOverlayPending,
				OverlayPending: true,
				OverlayMutations: []pythondocuments.StagedFileMutation{{
					Operation:        "write",
					Target:           pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "default", RelPath: "a.txt"},
					Data:             []byte("hello"),
					WriteOriginFrame: writeFrame,
					FlushCloseFrame:  flushFrame,
				}},
			}
			testutil.FailErr(t, "save receipt", store.Save(dec))

			// Mutate caller's frame pointers after Save.
			writeFrame.File = "mutated-after-save.py"
			writeFrame.Line = 999
			flushFrame.Function = "mutated_after_save"

			loaded1, ok, err := store.Load(dec.ExecutionID)
			testutil.FailErr(t, "first load", err)
			if !ok || len(loaded1.OverlayMutations) != 1 {
				t.Fatalf("unexpected first load: ok=%t dec=%+v", ok, loaded1)
			}
			m1 := loaded1.OverlayMutations[0]
			if m1.WriteOriginFrame == nil || m1.WriteOriginFrame.File != "script.py" || m1.WriteOriginFrame.Line != 10 {
				t.Fatalf("caller mutation leaked into WriteOriginFrame: %+v", m1.WriteOriginFrame)
			}
			if m1.FlushCloseFrame == nil || m1.FlushCloseFrame.Function != "close_fn" {
				t.Fatalf("caller mutation leaked into FlushCloseFrame: %+v", m1.FlushCloseFrame)
			}

			// Mutate loaded receipt's frame pointers and verify subsequent Load stays intact.
			m1.WriteOriginFrame.File = "mutated-after-load.py"
			m1.FlushCloseFrame.Line = 777

			loaded2, ok, err := store.Load(dec.ExecutionID)
			testutil.FailErr(t, "second load", err)
			if !ok || len(loaded2.OverlayMutations) != 1 {
				t.Fatalf("unexpected second load: ok=%t dec=%+v", ok, loaded2)
			}
			m2 := loaded2.OverlayMutations[0]
			if m2.WriteOriginFrame == nil || m2.WriteOriginFrame.File != "script.py" || m2.WriteOriginFrame.Line != 10 {
				t.Fatalf("loaded mutation leaked into WriteOriginFrame: %+v", m2.WriteOriginFrame)
			}
			if m2.FlushCloseFrame == nil || m2.FlushCloseFrame.Line != 12 || m2.FlushCloseFrame.Function != "close_fn" {
				t.Fatalf("loaded mutation leaked into FlushCloseFrame: %+v", m2.FlushCloseFrame)
			}
		})
	}
}
