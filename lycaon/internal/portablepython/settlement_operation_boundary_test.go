package portablepython_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
)

type idempotentEditorBridge struct {
	mu      sync.Mutex
	drafts  map[string]pythondocuments.EditorDraft
	applied map[string]pythondocuments.DocumentRevision
	writes  map[string]int
}

func newIdempotentEditorBridge(rel, initial string) *idempotentEditorBridge {
	return &idempotentEditorBridge{
		drafts: map[string]pythondocuments.EditorDraft{
			rel: {
				DocumentID: "doc-" + rel,
				Revision:   "1",
				Bytes:      []byte(initial),
				BaseSHA256: pythondocuments.SHA256Hex([]byte(initial)),
				Dirty:      true,
			},
		},
		applied: map[string]pythondocuments.DocumentRevision{},
		writes:  map[string]int{},
	}
}

func (e *idempotentEditorBridge) writeCount(rel string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.writes[rel]
}

func (e *idempotentEditorBridge) CaptureDraft(_ context.Context, _, _, rel string) (pythondocuments.EditorDraft, bool, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	d, ok := e.drafts[rel]
	return d, ok, nil
}

func (e *idempotentEditorBridge) PublishDraft(
	_ context.Context,
	opID, rootID, branch, rel string,
	baseRev pythondocuments.DocumentRevision,
	data []byte,
	begin func(),
) (pythondocuments.DocumentRevision, bool, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	d, ok := e.drafts[rel]
	if !ok {
		return pythondocuments.DocumentRevision{}, false, nil
	}
	if opID != "" {
		if prev, done := e.applied[opID]; done {
			return prev, true, nil
		}
	}
	if baseRev.DocumentRevision != "" && baseRev.DocumentRevision != d.Revision {
		return pythondocuments.DocumentRevision{}, true, &pythondocuments.RevisionConflictError{
			Conflict: pythonruntime.RevisionConflict{
				Target:           pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: rootID, Branch: branch, RelPath: rel},
				ExpectedRevision: baseRev.Identity(),
				ActualRevision:   d.Revision,
			},
		}
	}
	begin()
	nextRev := d.Revision + "+1"
	d.Revision = nextRev
	d.Bytes = append([]byte(nil), data...)
	d.BaseSHA256 = pythondocuments.SHA256Hex(data)
	e.drafts[rel] = d
	e.writes[rel]++
	committed := pythondocuments.DocumentRevision{
		RootID:           rootID,
		Branch:           branch,
		DocumentID:       d.DocumentID,
		DocumentRevision: nextRev,
		DiskSHA256:       d.BaseSHA256,
		UnsavedDraft:     true,
	}
	if opID != "" {
		e.applied[opID] = committed
	}
	return committed, true, nil
}

// TestEditorHostCrashBeforeOpSaveRecoversIdempotently verifies that a host-side
// interruption strictly after EditorBridge.PublishDraft commits and before
// OperationCommitted is persisted recovers via the editor's durable OperationID
// without duplicating the edit, on both mixed and file-only invocations.
func TestEditorHostCrashBeforeOpSaveRecoversIdempotently(t *testing.T) {
	for _, mixed := range []bool{true, false} {
		mode := "file_only"
		if mixed {
			mode = "mixed"
		}
		t.Run(mode, func(t *testing.T) {
			receiptDir := t.TempDir()
			workDir := t.TempDir()
			testutil.FailErr(t, "seed a.txt", os.WriteFile(filepath.Join(workDir, "a.txt"), []byte("seed"), 0o600))
			editor := newIdempotentEditorBridge("a.txt", "seed")
			door := newCountingDiskDoor(workDir)
			roots := []pythondocuments.HostRootConfig{{ID: "default", Dir: workDir}}
			execID := "editor-host-crash-" + mode

			store1 := pythondocuments.NewHostDocumentStore(roots, editor, door)
			store1.AfterEffectBeforeSave = func(string) error {
				return errors.New("simulated host crash after editor commit before op ledger save")
			}

			var dbs func(context.Context, string) (portablepython.Databases, error)
			code := `open("/workspace/a.txt", "w").write("edited")`
			if mixed {
				s := newStagedDatabase(t, true, "CREATE TABLE notes(k INTEGER PRIMARY KEY, v TEXT); INSERT INTO notes VALUES(1,'seed')")
				s.databases.SettlementStore = nil
				name := s.databases.Order[0]
				dbs = func(context.Context, string) (portablepython.Databases, error) { return s.databases, nil }
				code = `
import os, sqlite3
db = sqlite3.connect(os.environ['db'] + '/` + name + `')
db.execute("INSERT INTO notes VALUES(2,'ed')")
db.commit()
db.close()
open("/workspace/a.txt", "w").write("edited")
`
			}

			svc1 := newDurablePortablePythonService(t, receiptDir)
			specs := []pythondocuments.RootSpec{{ID: "default", Label: "workspace", GuestPath: "/workspace", Default: true}}
			req := portablepython.ToolRequest{
				ExecutionID: execID,
				CallID:      execID,
				SessionID:   "sess-ed-" + mode,
				Actor:       "coordinator",
				View:        "primary",
				Surface:     "agent",
				Store:       store1,
				RootSpecs:   specs,
				Settlement:  portablepython.SettlementOptions{ProjectID: "proj-ed"},
				Databases:   portablepython.DatabaseAccess{Open: dbs},
				RawArgs:     map[string]any{"code": code},
			}
			resp1, err := svc1.ExecuteTool(t.Context(), req)
			testutil.FailErr(t, "initial run", err)
			if resp1.Databases == nil || !resp1.Databases.OverlayPending {
				t.Fatalf("expected overlay_pending after host crash before op save, got %+v", resp1.Databases)
			}
			if editor.writeCount("a.txt") != 1 {
				t.Fatalf("expected 1 editor write before crash, got %d", editor.writeCount("a.txt"))
			}

			// Fresh Service + fresh HostDocumentStore recovers via editor OperationID without repeating the write!
			req.Store = pythondocuments.NewHostDocumentStore(roots, editor, door)
			svc2 := newDurablePortablePythonService(t, receiptDir)
			resp2, err := svc2.ExecuteTool(t.Context(), req)
			testutil.FailErr(t, "fresh-service recovery", err)
			if !resp2.CleanCompletion || resp2.Databases == nil || resp2.Databases.Outcome != portablepython.DatabasePublished {
				t.Fatalf("expected published recovery, got clean=%t db=%+v", resp2.CleanCompletion, resp2.Databases)
			}
			if editor.writeCount("a.txt") != 1 {
				t.Fatalf("expected zero duplicate editor writes on recovery, got %d", editor.writeCount("a.txt"))
			}
		})
	}
}

// TestUnresolvedPendingOperationPreservedWithoutReapply verifies that when a
// host-side crash or failed operation persistence leaves OperationPending and
// the disk effect owner cannot establish the outcome, fresh-service recovery
// preserves unresolved OverlayPending state rather than repeating the write or
// guessing from equal bytes.
func TestUnresolvedPendingOperationPreservedWithoutReapply(t *testing.T) {
	receiptDir := t.TempDir()
	workDir := t.TempDir()
	door := newCountingDiskDoor(workDir)
	roots := []pythondocuments.HostRootConfig{{ID: "default", Dir: workDir}}
	specs := []pythondocuments.RootSpec{{ID: "default", Label: "workspace", GuestPath: "/workspace", Default: true}}
	execID := "unresolved-op-preserved"

	store1 := pythondocuments.NewHostDocumentStore(roots, nil, door)
	store1.AfterEffectBeforeSave = func(string) error {
		return errors.New("simulated host crash after disk write before op ledger save")
	}

	svc1 := newDurablePortablePythonService(t, receiptDir)
	req := portablepython.ToolRequest{
		ExecutionID: execID,
		CallID:      execID,
		SessionID:   "sess-unresolved",
		Actor:       "coordinator",
		View:        "primary",
		Surface:     "agent",
		Store:       store1,
		RootSpecs:   specs,
		Settlement:  portablepython.SettlementOptions{ProjectID: "proj-unresolved"},
		RawArgs:     map[string]any{"code": `open("/workspace/a.txt", "w").write("payload")`},
	}
	resp1, err := svc1.ExecuteTool(t.Context(), req)
	testutil.FailErr(t, "initial run", err)
	if resp1.Databases == nil || !resp1.Databases.OverlayPending {
		t.Fatalf("expected overlay_pending, got %+v", resp1.Databases)
	}
	if door.count("a.txt") != 1 {
		t.Fatalf("expected 1 initial disk write, got %d", door.count("a.txt"))
	}

	// Fresh Service cannot establish outcome from non-resolver door: must preserve unresolved state!
	req.Store = pythondocuments.NewHostDocumentStore(roots, nil, door)
	svc2 := newDurablePortablePythonService(t, receiptDir)
	_, err = svc2.ExecuteTool(t.Context(), req)
	var unresolvedErr *pythondocuments.OperationOutcomeUnresolvedError
	if !errors.As(err, &unresolvedErr) {
		t.Fatalf("expected OperationOutcomeUnresolvedError on reopen without owner evidence, got %v", err)
	}
	if door.count("a.txt") != 1 {
		t.Fatalf("must not repeat mutation when outcome is unresolved: got %d writes", door.count("a.txt"))
	}
	reopened, err := portablepython.NewSettlementReceiptStore(receiptDir)
	testutil.FailErr(t, "reopen store", err)
	dec, ok, err := reopened.Load(execID)
	if err != nil || !ok || !dec.OverlayPending || dec.Decision != portablepython.DatabaseOverlayPending {
		t.Fatalf("unresolved state was lost or misclassified: ok=%t err=%v dec=%+v", ok, err, dec)
	}
}

// TestPartialModifiedMoveRecoversAcrossFreshService verifies that interrupting
// a modified-bytes move in PythonMutationDoor strictly between destination
// write (:move_write) and source removal (:move_delete) recovers cleanly on
// fresh-service restart without duplicating destination write or misclassifying
// it as an external conflict, on both mixed and file-only invocations.
func TestPartialModifiedMoveRecoversAcrossFreshService(t *testing.T) {
	for _, mixed := range []bool{true, false} {
		mode := "file_only"
		if mixed {
			mode = "mixed"
		}
		t.Run(mode, func(t *testing.T) {
			receiptDir := t.TempDir()
			workDir := t.TempDir()
			testutil.FailErr(t, "seed src.txt", os.WriteFile(filepath.Join(workDir, "src.txt"), []byte("before"), 0o600))
			roots := []pythondocuments.HostRootConfig{{ID: "default", Dir: workDir}}
			execID := "partial-modified-move-" + mode

			door1 := native.NewPythonMutationDoor(tools.ToolContext{}, roots)

			var dbs func(context.Context, string) (portablepython.Databases, error)
			code := `
open("src.txt", "w").write("after-move")
import os
os.rename("src.txt", "dst.txt")
`
			if mixed {
				s := newStagedDatabase(t, true, "CREATE TABLE notes(k INTEGER PRIMARY KEY, v TEXT); INSERT INTO notes VALUES(1,'seed')")
				s.databases.SettlementStore = nil
				name := s.databases.Order[0]
				dbs = func(context.Context, string) (portablepython.Databases, error) { return s.databases, nil }
				code = `
import os, sqlite3
db = sqlite3.connect(os.environ['db'] + '/` + name + `')
db.execute("INSERT INTO notes VALUES(2,'mv')")
db.commit()
db.close()
open("src.txt", "w").write("after-move")
os.rename("src.txt", "dst.txt")
`
			}

			svc1 := newDurablePortablePythonService(t, receiptDir)
			req := portablepython.ToolRequest{
				ExecutionID:  execID,
				CallID:       execID,
				SessionID:    "sess-mv-" + mode,
				Actor:        "coordinator",
				View:         "primary",
				Surface:      "agent",
				Roots:        roots,
				MutationDoor: interruptedMoveDoor{PythonMutationDoor: door1},
				Settlement:   portablepython.SettlementOptions{ProjectID: "proj-mv"},
				Databases:    portablepython.DatabaseAccess{Open: dbs},
				RawArgs:      map[string]any{"code": code},
			}
			resp1, err := svc1.ExecuteTool(t.Context(), req)
			testutil.FailErr(t, "initial partial move run", err)
			if resp1.Databases == nil || !resp1.Databases.OverlayPending {
				t.Fatalf("expected overlay_pending after partial move crash, got %+v", resp1.Databases)
			}
			// Destination landed; source still present!
			gotDst, err := os.ReadFile(filepath.Join(workDir, "dst.txt"))
			testutil.FailErr(t, "read dst.txt", err)
			if string(gotDst) != "after-move" {
				t.Fatalf("dst.txt = %q, want after-move", string(gotDst))
			}
			if _, err := os.Stat(filepath.Join(workDir, "src.txt")); err != nil {
				t.Fatalf("expected src.txt still present after interrupted delete, got %v", err)
			}

			// Fresh Service + fresh PythonMutationDoor recovers :move_write and completes :move_delete!
			req.MutationDoor = native.NewPythonMutationDoor(tools.ToolContext{}, roots)
			svc2 := newDurablePortablePythonService(t, receiptDir)
			resp2, err := svc2.ExecuteTool(t.Context(), req)
			testutil.FailErr(t, "fresh-service partial move recovery", err)
			if !resp2.CleanCompletion || resp2.Databases == nil || resp2.Databases.Outcome != portablepython.DatabasePublished {
				t.Fatalf("expected published partial move recovery, got clean=%t db=%+v", resp2.CleanCompletion, resp2.Databases)
			}
			if _, err := os.Stat(filepath.Join(workDir, "src.txt")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("expected src.txt deleted after recovery, got %v", err)
			}
			gotDst2, err := os.ReadFile(filepath.Join(workDir, "dst.txt"))
			testutil.FailErr(t, "read dst.txt after recovery", err)
			if string(gotDst2) != "after-move" {
				t.Fatalf("dst.txt after recovery = %q, want after-move", string(gotDst2))
			}
		})
	}
}

// TestSettlementAppliesFileTimes stops a settlement after each of its steps in
// turn and finishes it on a fresh service. Every time the program set must be
// on disk: on a file it wrote, on one it only touched, and on a folder whose
// own time the program's new file changed.
func TestSettlementAppliesFileTimes(t *testing.T) {
	errStopped := errors.New("stopped between steps")
	want := time.Unix(1_600_000_000, 0)
	for stopAfter := 0; ; stopAfter++ {
		stopped := false
		ok := t.Run(fmt.Sprintf("stopped_after_step_%d", stopAfter), func(t *testing.T) {
			receiptDir, workDir := t.TempDir(), t.TempDir()
			testutil.FailErr(t, "seed folder", os.Mkdir(filepath.Join(workDir, "sub"), 0o755))
			testutil.FailErr(t, "seed touched.txt", os.WriteFile(filepath.Join(workDir, "touched.txt"), []byte("kept"), 0o600))
			roots := []pythondocuments.HostRootConfig{{ID: "default", Dir: workDir}}
			steps := 0
			req := portablepython.ToolRequest{
				ExecutionID: "file-times", CallID: "file-times", SessionID: "sess-times",
				Actor: "coordinator", View: "primary", Surface: "agent",
				Roots:        roots,
				MutationDoor: native.NewPythonMutationDoor(tools.ToolContext{}, roots),
				Settlement: portablepython.SettlementOptions{ProjectID: "proj-times", StepHook: func(_ context.Context, step string) error {
					if !strings.HasPrefix(step, "overlay_mutation_after:") {
						return nil
					}
					steps++
					if steps == stopAfter {
						stopped = true
						return errStopped
					}
					return nil
				}},
				RawArgs: map[string]any{"code": `
import os
open("written.txt", "w").write("new")
open("sub/child.txt", "w").write("new")
for name in ("written.txt", "touched.txt", "sub"):
    os.utime(name, (1600000000, 1600000000))
`},
			}
			resp, err := newDurablePortablePythonService(t, receiptDir).ExecuteTool(t.Context(), req)
			testutil.FailErr(t, "first run", err)
			if stopped {
				req.Settlement.StepHook = nil
				req.MutationDoor = native.NewPythonMutationDoor(tools.ToolContext{}, roots)
				resp, err = newDurablePortablePythonService(t, receiptDir).ExecuteTool(t.Context(), req)
				testutil.FailErr(t, "finish on a fresh service", err)
			}
			if !resp.CleanCompletion {
				t.Fatalf("settlement did not finish: stop=%+v settlement=%+v stderr=%q", resp.Stop, resp.Settlement, resp.Stderr)
			}
			for _, name := range []string{"written.txt", "touched.txt", "sub"} {
				info, err := os.Stat(filepath.Join(workDir, name))
				testutil.FailErr(t, "stat "+name, err)
				if !info.ModTime().Equal(want) {
					t.Errorf("%s modified %s, want %s", name, info.ModTime(), want)
				}
			}
		})
		if !ok || (stopAfter > 0 && !stopped) {
			return
		}
	}
}
