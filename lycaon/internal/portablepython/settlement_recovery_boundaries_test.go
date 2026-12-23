package portablepython_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/testutil"
)

type countingDiskDoor struct {
	mu      sync.Mutex
	rootDir string
	calls   map[string]int
}

func newCountingDiskDoor(rootDir string) *countingDiskDoor {
	return &countingDiskDoor{rootDir: rootDir, calls: map[string]int{}}
}

func (d *countingDiskDoor) count(rel string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.calls[rel]
}

func (d *countingDiskDoor) ApplyFile(_ context.Context, req pythondocuments.PublishWriteRequest) (pythondocuments.PublishResult, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	full := filepath.Join(d.rootDir, filepath.FromSlash(req.Target.RelPath))
	var cur pythondocuments.DocumentRevision
	if existing, err := os.ReadFile(full); err == nil {
		sha := pythondocuments.SHA256Hex(existing)
		cur = pythondocuments.DocumentRevision{
			RootID:           req.Target.RootID,
			Branch:           req.Target.Branch,
			DocumentRevision: "disk:" + sha,
			DiskSHA256:       sha,
		}
	} else if errors.Is(err, os.ErrNotExist) {
		cur = pythondocuments.DocumentRevision{
			RootID: req.Target.RootID,
			Branch: req.Target.Branch,
			Absent: true,
		}
	} else {
		return pythondocuments.PublishResult{}, err
	}
	if !req.BaseRevision.Matches(cur) {
		c := &pythonruntime.RevisionConflict{
			Target:           req.Target,
			ExpectedRevision: req.BaseRevision.Identity(),
			ActualRevision:   cur.Identity(),
		}
		return pythondocuments.PublishResult{Conflict: c}, &pythondocuments.RevisionConflictError{Conflict: *c}
	}
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return pythondocuments.PublishResult{}, err
	}
	if err := os.WriteFile(full, req.Bytes, 0o600); err != nil {
		return pythondocuments.PublishResult{}, err
	}
	d.calls[req.Target.RelPath]++
	return pythondocuments.PublishResult{
		CommittedRevision: pythondocuments.DocumentRevision{
			RootID:           req.Target.RootID,
			Branch:           req.Target.Branch,
			DocumentRevision: pythondocuments.SHA256Hex(req.Bytes),
			DiskSHA256:       pythondocuments.SHA256Hex(req.Bytes),
		},
		BytesWritten: int64(len(req.Bytes)),
	}, nil
}

func (d *countingDiskDoor) RemovePath(_ context.Context, req pythondocuments.PublishDeleteRequest) (pythondocuments.PublishResult, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	full := filepath.Join(d.rootDir, filepath.FromSlash(req.Target.RelPath))
	if err := os.Remove(full); err != nil && !errors.Is(err, os.ErrNotExist) {
		return pythondocuments.PublishResult{}, err
	}
	d.calls[req.Target.RelPath]++
	return pythondocuments.PublishResult{
		CommittedRevision: pythondocuments.DocumentRevision{
			RootID: req.Target.RootID,
			Branch: req.Target.Branch,
			Absent: true,
		},
	}, nil
}

func (d *countingDiskDoor) RenamePath(_ context.Context, req pythondocuments.PublishMoveRequest) (pythondocuments.PublishResult, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	src := filepath.Join(d.rootDir, filepath.FromSlash(req.Source.RelPath))
	dst := filepath.Join(d.rootDir, filepath.FromSlash(req.Target.RelPath))
	if err := os.Rename(src, dst); err != nil {
		return pythondocuments.PublishResult{}, err
	}
	d.calls[req.Target.RelPath]++
	return pythondocuments.PublishResult{
		CommittedRevision: pythondocuments.DocumentRevision{
			RootID: req.Target.RootID,
			Branch: req.Target.Branch,
		},
	}, nil
}

func (d *countingDiskDoor) SetTimesPath(_ context.Context, req pythondocuments.PublishSetTimesRequest) (pythondocuments.PublishResult, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.calls[req.Target.RelPath]++
	return pythondocuments.PublishResult{CommittedRevision: req.BaseRevision}, nil
}

func (d *countingDiskDoor) MkdirPath(_ context.Context, req pythondocuments.PublishMkdirRequest) (pythondocuments.PublishResult, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	full := filepath.Join(d.rootDir, filepath.FromSlash(req.Target.RelPath))
	if err := os.MkdirAll(full, 0o755); err != nil {
		return pythondocuments.PublishResult{}, err
	}
	d.calls[req.Target.RelPath]++
	return pythondocuments.PublishResult{
		CommittedRevision: pythondocuments.DocumentRevision{
			RootID: req.Target.RootID,
			Branch: req.Target.Branch,
		},
	}, nil
}

// TestOverlayCrashBeforeAppliedSaveRecoversWithoutDuplicateWrites verifies
// interruption strictly between host document publication and AppliedMutations
// receipt persistence for both mixed and file-only commits via production
// HostDocumentStore construction and fresh Service restart, while preserving
// real external conflicts and DocumentEvidence.
func TestOverlayCrashBeforeAppliedSaveRecoversWithoutDuplicateWrites(t *testing.T) {
	t.Run("mixed", func(t *testing.T) {
		receiptDir := t.TempDir()
		workDir := t.TempDir()
		door := newCountingDiskDoor(workDir)
		s := newStagedDatabase(t, true, "CREATE TABLE notes(k INTEGER PRIMARY KEY, v TEXT); INSERT INTO notes VALUES(1,'seed')")
		name := s.databases.Order[0]
		execID := "crash-before-applied-mixed"
		roots := []pythondocuments.HostRootConfig{{ID: "default", Dir: workDir}}

		svc1 := newDurablePortablePythonService(t, receiptDir)
		s.databases.SettlementStore = nil
		s.databases.StepHook = func(_ context.Context, step string) error {
			if step == "overlay_mutation_before_save:workspace/default/a.txt" {
				return errors.New("simulated crash between doc write and receipt save")
			}
			return nil
		}
		code := `
import os, sqlite3
db = sqlite3.connect(os.environ['db'] + '/` + name + `')
db.execute("INSERT INTO notes VALUES(2,'from-mixed')")
db.commit()
db.close()
open("a.txt", "w").write("alpha")
open("b.txt", "w").write("beta")
`
		req := portablepython.ToolRequest{
			ExecutionID:  execID,
			CallID:       execID,
			SessionID:    "sess-mixed-before-save",
			Actor:        "coordinator",
			View:         "primary",
			Surface:      "agent",
			Roots:        roots,
			MutationDoor: door,
			Settlement:   portablepython.SettlementOptions{ProjectID: "proj-mixed"},
			Databases:    portablepython.DatabaseAccess{Open: func(context.Context, string) (portablepython.Databases, error) { return s.databases, nil }},
			RawArgs:      map[string]any{"code": code},
		}
		resp1, err := svc1.ExecuteTool(t.Context(), req)
		testutil.FailErr(t, "initial mixed run", err)
		if resp1.Databases == nil || !resp1.Databases.OverlayPending {
			t.Fatalf("expected overlay_pending, got %+v", resp1.Databases)
		}
		if door.count("a.txt") != 1 || door.count("b.txt") != 0 {
			t.Fatalf("expected a.txt written once and b.txt unwritten, got a=%d b=%d", door.count("a.txt"), door.count("b.txt"))
		}
		reopened, err := portablepython.NewSettlementReceiptStore(receiptDir)
		testutil.FailErr(t, "reopen store", err)
		dec, ok, err := reopened.Load(execID)
		if err != nil || !ok || len(dec.AppliedMutations) != 0 {
			t.Fatalf("expected a.txt absent from AppliedMutations before save, ok=%t err=%v applied=%v", ok, err, dec.AppliedMutations)
		}

		// Fresh Service restart via production construction recovers without duplicating a.txt!
		s.databases.StepHook = nil
		svc2 := newDurablePortablePythonService(t, receiptDir)
		resp2, err := svc2.ExecuteTool(t.Context(), req)
		testutil.FailErr(t, "mixed restart replay", err)
		if !resp2.CleanCompletion || resp2.Databases == nil || resp2.Databases.Outcome != portablepython.DatabasePublished {
			t.Fatalf("expected clean published replay, got clean=%t db=%+v", resp2.CleanCompletion, resp2.Databases)
		}
		if door.count("a.txt") != 1 || door.count("b.txt") != 1 {
			t.Fatalf("expected zero duplicate writes on replay, got a=%d b=%d", door.count("a.txt"), door.count("b.txt"))
		}
		if resp2.DocumentEvidence == nil || len(resp2.DocumentEvidence.Publications()) < 2 {
			t.Fatalf("expected DocumentEvidence publications recorded on replay, got %+v", resp2.DocumentEvidence.Publications())
		}
		if gotOutbox := queryInt64(t, s.committed, "SELECT count(*) FROM howl_outbox WHERE id='overlay:"+execID+"'"); gotOutbox != 0 {
			t.Fatalf("outbox not deleted after recovery: count=%d", gotOutbox)
		}
	})

	t.Run("file_only", func(t *testing.T) {
		receiptDir := t.TempDir()
		workDir := t.TempDir()
		door := newCountingDiskDoor(workDir)
		execID := "crash-before-applied-file-only"
		roots := []pythondocuments.HostRootConfig{{ID: "default", Dir: workDir}}

		svc1 := newDurablePortablePythonService(t, receiptDir)
		req := portablepython.ToolRequest{
			ExecutionID:  execID,
			CallID:       execID,
			SessionID:    "sess-fo-before-save",
			Actor:        "coordinator",
			View:         "primary",
			Surface:      "agent",
			Roots:        roots,
			MutationDoor: door,
			Settlement: portablepython.SettlementOptions{
				ProjectID: "proj-fo",
				StepHook: func(_ context.Context, step string) error {
					if step == "overlay_mutation_before_save:workspace/default/a.txt" {
						return errors.New("simulated crash before file-only AppliedMutations save")
					}
					return nil
				},
			},
			RawArgs: map[string]any{"code": `
open("a.txt", "w").write("alpha")
open("b.txt", "w").write("beta")
`},
		}
		resp1, err := svc1.ExecuteTool(t.Context(), req)
		testutil.FailErr(t, "initial file-only run", err)
		if resp1.Databases == nil || !resp1.Databases.OverlayPending {
			t.Fatalf("expected file-only overlay_pending, got %+v", resp1.Databases)
		}
		if door.count("a.txt") != 1 || door.count("b.txt") != 0 {
			t.Fatalf("expected a=1 b=0, got a=%d b=%d", door.count("a.txt"), door.count("b.txt"))
		}

		req.Settlement.StepHook = nil
		svc2 := newDurablePortablePythonService(t, receiptDir)
		resp2, err := svc2.ExecuteTool(t.Context(), req)
		testutil.FailErr(t, "file-only restart replay", err)
		if !resp2.CleanCompletion || resp2.Databases == nil || resp2.Databases.Outcome != portablepython.DatabasePublished {
			t.Fatalf("expected clean published file-only replay, got clean=%t db=%+v", resp2.CleanCompletion, resp2.Databases)
		}
		if door.count("a.txt") != 1 || door.count("b.txt") != 1 {
			t.Fatalf("expected zero duplicate writes on file-only replay, got a=%d b=%d", door.count("a.txt"), door.count("b.txt"))
		}
		if resp2.DocumentEvidence == nil || len(resp2.DocumentEvidence.Publications()) < 2 {
			t.Fatalf("expected DocumentEvidence publications on file-only replay, got %+v", resp2.DocumentEvidence.Publications())
		}
	})
}

func TestExternalConflictPreservedEvenWithEqualBytes(t *testing.T) {
	receiptDir := t.TempDir()
	workDir := t.TempDir()
	testutil.FailErr(t, "seed a.txt", os.WriteFile(filepath.Join(workDir, "a.txt"), []byte("v1"), 0o600))
	door := newCountingDiskDoor(workDir)
	execID := "external-conflict-not-guessed"
	roots := []pythondocuments.HostRootConfig{{ID: "default", Dir: workDir}}

	svc1 := newDurablePortablePythonService(t, receiptDir)
	req := portablepython.ToolRequest{
		ExecutionID:  execID,
		CallID:       execID,
		SessionID:    "sess-ext-conflict",
		Actor:        "coordinator",
		View:         "primary",
		Surface:      "agent",
		Roots:        roots,
		MutationDoor: door,
		Settlement: portablepython.SettlementOptions{
			ProjectID: "proj-ext",
			StepHook: func(_ context.Context, step string) error {
				if step == "overlay_publish" {
					// External writer modifies a.txt with identical target bytes (not in our operation ledger!).
					return os.WriteFile(filepath.Join(workDir, "a.txt"), []byte("v2"), 0o600)
				}
				return nil
			},
		},
		RawArgs: map[string]any{"code": `open("a.txt", "w").write("v2")`},
	}
	resp1, err := svc1.ExecuteTool(t.Context(), req)
	testutil.FailErr(t, "external conflict run", err)
	if resp1.Databases == nil || resp1.Databases.Outcome != portablepython.DatabasePartialSettlement {
		t.Fatalf("expected partial_settlement on external conflict even with equal bytes, got %+v", resp1.Databases)
	}
	if door.count("a.txt") != 0 {
		t.Fatalf("expected zero door writes on external conflict, got %d", door.count("a.txt"))
	}
}

// TestOutboxPreservedOnFailedConflictSaveAndDeletedOnReplay verifies both:
//  1. When saving a conflict partial_settlement receipt fails, main.howl_outbox
//     is NEVER deleted (payload preserved until the decision is durable).
//  2. When interruption occurs strictly after a terminal receipt save (success
//     or conflict) and before DeleteOverlayOutbox, replay deletes the outbox
//     without republishing file mutations.
func TestOutboxPreservedOnFailedConflictSaveAndDeletedOnReplay(t *testing.T) {
	t.Run("conflict_save_failure_preserves_outbox", func(t *testing.T) {
		receiptDir := t.TempDir()
		workDir := t.TempDir()
		testutil.FailErr(t, "seed a.txt", os.WriteFile(filepath.Join(workDir, "a.txt"), []byte("v1"), 0o600))
		door := newCountingDiskDoor(workDir)
		s := newStagedDatabase(t, true, "CREATE TABLE notes(k INTEGER PRIMARY KEY, v TEXT); INSERT INTO notes VALUES(1,'seed')")
		name := s.databases.Order[0]
		execID := "conflict-save-fail-preserves-outbox"
		roots := []pythondocuments.HostRootConfig{{ID: "default", Dir: workDir}}

		svc1 := newDurablePortablePythonService(t, receiptDir)
		s.databases.SettlementStore = nil
		s.databases.StepHook = func(_ context.Context, step string) error {
			if step == "overlay_mutation:workspace/default/a.txt" {
				// Cause external file conflict AND make receiptDir read-only so terminal conflict save fails!
				if err := os.WriteFile(filepath.Join(workDir, "a.txt"), []byte("external-edit"), 0o600); err != nil {
					return err
				}
				return os.Chmod(receiptDir, 0o500)
			}
			return nil
		}
		t.Cleanup(func() { _ = os.Chmod(receiptDir, 0o700) })

		req := portablepython.ToolRequest{
			ExecutionID:  execID,
			CallID:       execID,
			SessionID:    "sess-outbox-preserve",
			Actor:        "coordinator",
			View:         "primary",
			Surface:      "agent",
			Roots:        roots,
			MutationDoor: door,
			Settlement:   portablepython.SettlementOptions{ProjectID: "proj-outbox"},
			Databases:    portablepython.DatabaseAccess{Open: func(context.Context, string) (portablepython.Databases, error) { return s.databases, nil }},
			RawArgs: map[string]any{"code": `
import os, sqlite3
db = sqlite3.connect(os.environ['db'] + '/` + name + `')
db.execute("INSERT INTO notes VALUES(2,'conflict-save-fail')")
db.commit()
db.close()
open("a.txt", "w").write("agent-edit")
`},
		}
		_, err := svc1.ExecuteTool(t.Context(), req)
		testutil.FailErr(t, "conflict with read-only receipt dir", err)
		if gotOutbox := queryInt64(t, s.committed, "SELECT count(*) FROM howl_outbox WHERE id='overlay:"+execID+"'"); gotOutbox != 1 {
			t.Fatalf("outbox was deleted despite failed conflict save: count=%d", gotOutbox)
		}
	})

	for _, tc := range []struct {
		name           string
		injectConflict bool
		wantOutcome    portablepython.DatabaseOutcome
		wantClean      bool
		wantDoorWrites int
	}{
		{name: "success_outbox_cleanup_replay", injectConflict: false, wantOutcome: portablepython.DatabasePublished, wantClean: true, wantDoorWrites: 1},
		{name: "conflict_outbox_cleanup_replay", injectConflict: true, wantOutcome: portablepython.DatabasePartialSettlement, wantClean: false, wantDoorWrites: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			receiptDir := t.TempDir()
			workDir := t.TempDir()
			testutil.FailErr(t, "seed a.txt", os.WriteFile(filepath.Join(workDir, "a.txt"), []byte("v1"), 0o600))
			door := newCountingDiskDoor(workDir)
			s := newStagedDatabase(t, true, "CREATE TABLE notes(k INTEGER PRIMARY KEY, v TEXT); INSERT INTO notes VALUES(1,'seed')")
			name := s.databases.Order[0]
			execID := "outbox-cleanup-" + tc.name
			roots := []pythondocuments.HostRootConfig{{ID: "default", Dir: workDir}}

			svc1 := newDurablePortablePythonService(t, receiptDir)
			s.databases.SettlementStore = nil
			s.databases.StepHook = func(_ context.Context, step string) error {
				if tc.injectConflict && step == "overlay_mutation:workspace/default/a.txt" {
					return os.WriteFile(filepath.Join(workDir, "a.txt"), []byte("external-edit"), 0o600)
				}
				if step == "outbox_delete" {
					return errors.New("simulated crash before DeleteOverlayOutbox")
				}
				return nil
			}
			req := portablepython.ToolRequest{
				ExecutionID:  execID,
				CallID:       execID,
				SessionID:    "sess-outbox-del",
				Actor:        "coordinator",
				View:         "primary",
				Surface:      "agent",
				Roots:        roots,
				MutationDoor: door,
				Settlement:   portablepython.SettlementOptions{ProjectID: "proj-outbox-del"},
				Databases:    portablepython.DatabaseAccess{Open: func(context.Context, string) (portablepython.Databases, error) { return s.databases, nil }},
				RawArgs: map[string]any{"code": `
import os, sqlite3
db = sqlite3.connect(os.environ['db'] + '/` + name + `')
db.execute("INSERT INTO notes VALUES(2,'outbox-del')")
db.commit()
db.close()
open("a.txt", "w").write("agent-edit")
`},
			}
			_, err := svc1.ExecuteTool(t.Context(), req)
			testutil.FailErr(t, "initial run before outbox delete", err)
			if gotOutbox := queryInt64(t, s.committed, "SELECT count(*) FROM howl_outbox WHERE id='overlay:"+execID+"'"); gotOutbox != 1 {
				t.Fatalf("expected outbox row still present after interrupted delete, got %d", gotOutbox)
			}
			if door.count("a.txt") != tc.wantDoorWrites {
				t.Fatalf("initial door writes=%d want %d", door.count("a.txt"), tc.wantDoorWrites)
			}

			// Fresh Service replay deletes the outbox WITHOUT republishing!
			s.databases.StepHook = nil
			svc2 := newDurablePortablePythonService(t, receiptDir)
			resp2, err := svc2.ExecuteTool(t.Context(), req)
			testutil.FailErr(t, "replay outbox cleanup", err)
			if resp2.CleanCompletion != tc.wantClean || resp2.Databases == nil || resp2.Databases.Outcome != tc.wantOutcome {
				t.Fatalf("replay got clean=%t db=%+v, want clean=%t outcome=%s", resp2.CleanCompletion, resp2.Databases, tc.wantClean, tc.wantOutcome)
			}
			if gotOutbox := queryInt64(t, s.committed, "SELECT count(*) FROM howl_outbox WHERE id='overlay:"+execID+"'"); gotOutbox != 0 {
				t.Fatalf("expected outbox row deleted on replay, got %d", gotOutbox)
			}
			if door.count("a.txt") != tc.wantDoorWrites {
				t.Fatalf("replay republished file mutation: got %d want %d", door.count("a.txt"), tc.wantDoorWrites)
			}
		})
	}
}

// TestAttachWorkspaceSettlementFailClosedAndCrossServiceAcquire verifies:
//  1. Database authority/setup errors in attachWorkspaceSettlement fail closed
//     and never bypass durable settlement or execute Python.
//  2. Permitted file-only execution (empty database set) stays under durable
//     fileOnlySettlement.
//  3. Acquire enforces duplicate exclusion across independent Service/store
//     instances sharing the same SettlementReceiptDir.
func TestAttachWorkspaceSettlementFailClosedAndCrossServiceAcquire(t *testing.T) {
	t.Run("database_authority_error_fails_closed", func(t *testing.T) {
		receiptDir := t.TempDir()
		workDir := t.TempDir()
		door := newCountingDiskDoor(workDir)
		svc := newDurablePortablePythonService(t, receiptDir)
		_, err := svc.ExecuteTool(t.Context(), portablepython.ToolRequest{
			ExecutionID:  "db-auth-error-fail-closed",
			CallID:       "db-auth-error-fail-closed",
			SessionID:    "sess-auth-err",
			Actor:        "coordinator",
			View:         "primary",
			Surface:      "agent",
			Roots:        []pythondocuments.HostRootConfig{{ID: "default", Dir: workDir}},
			MutationDoor: door,
			Settlement:   portablepython.SettlementOptions{ProjectID: "proj-auth"},
			Databases: portablepython.DatabaseAccess{Open: func(context.Context, string) (portablepython.Databases, error) {
				return portablepython.Databases{}, errors.New("database authority denied")
			}},
			RawArgs: map[string]any{"code": `open("bypassed.txt", "w").write("nope")`},
		})
		if err == nil {
			t.Fatal("expected fail-closed error when req.Databases returns an error")
		}
		if door.count("bypassed.txt") != 0 {
			t.Fatalf("Python executed despite database authority error: writes=%d", door.count("bypassed.txt"))
		}
	})

	t.Run("nil_session_fails_closed", func(t *testing.T) {
		receiptDir := t.TempDir()
		workDir := t.TempDir()
		door := newCountingDiskDoor(workDir)
		svc := newDurablePortablePythonService(t, receiptDir)
		_, err := svc.ExecuteTool(t.Context(), portablepython.ToolRequest{
			ExecutionID:  "db-nil-session-fail-closed",
			CallID:       "db-nil-session-fail-closed",
			SessionID:    "sess-nil-sess",
			Actor:        "coordinator",
			View:         "primary",
			Surface:      "agent",
			Roots:        []pythondocuments.HostRootConfig{{ID: "default", Dir: workDir}},
			MutationDoor: door,
			Settlement:   portablepython.SettlementOptions{ProjectID: "proj-nil"},
			Databases: portablepython.DatabaseAccess{Open: func(context.Context, string) (portablepython.Databases, error) {
				// Non-empty Order with nil Broker/Validate causes newWorkspaceSession to return nil.
				return portablepython.Databases{
					Namespace: "db",
					Order:     []string{"broken.db"},
					Roots:     map[string]string{"broken.db": "/nonexistent/broken.db"},
				}, nil
			}},
			RawArgs: map[string]any{"code": `open("bypassed.txt", "w").write("nope")`},
		})
		if err == nil {
			t.Fatal("expected fail-closed error when workspace session initialization fails")
		}
		if door.count("bypassed.txt") != 0 {
			t.Fatalf("Python executed despite nil workspace session: writes=%d", door.count("bypassed.txt"))
		}
	})

	t.Run("empty_databases_uses_durable_file_only", func(t *testing.T) {
		receiptDir := t.TempDir()
		workDir := t.TempDir()
		door := newCountingDiskDoor(workDir)
		svc := newDurablePortablePythonService(t, receiptDir)
		execID := "empty-db-uses-file-only"
		resp, err := svc.ExecuteTool(t.Context(), portablepython.ToolRequest{
			ExecutionID:  execID,
			CallID:       execID,
			SessionID:    "sess-empty-db",
			Actor:        "coordinator",
			View:         "primary",
			Surface:      "agent",
			Roots:        []pythondocuments.HostRootConfig{{ID: "default", Dir: workDir}},
			MutationDoor: door,
			Settlement:   portablepython.SettlementOptions{ProjectID: "proj-empty-db"},
			Databases: portablepython.DatabaseAccess{Open: func(context.Context, string) (portablepython.Databases, error) {
				return portablepython.Databases{}, nil
			}},
			RawArgs: map[string]any{"code": `open("ok.txt", "w").write("durable")`},
		})
		testutil.FailErr(t, "empty databases file-only run", err)
		if !resp.CleanCompletion || resp.Databases == nil || resp.Databases.Outcome != portablepython.DatabasePublished {
			t.Fatalf("expected durable file-only published outcome, got clean=%t db=%+v", resp.CleanCompletion, resp.Databases)
		}
		reopened, err := portablepython.NewSettlementReceiptStore(receiptDir)
		testutil.FailErr(t, "reopen receipt store", err)
		dec, ok, err := reopened.Load(execID)
		if err != nil || !ok || dec.Kind != portablepython.CommitKindFileOnly || dec.Decision != portablepython.DatabasePublished {
			t.Fatalf("expected persisted file_only receipt, ok=%t err=%v dec=%+v", ok, err, dec)
		}
	})

	t.Run("cross_service_acquire_serializes_duplicates", func(t *testing.T) {
		receiptDir := t.TempDir()
		store1, err := portablepython.NewSettlementReceiptStore(receiptDir)
		testutil.FailErr(t, "store1", err)
		store2, err := portablepython.NewSettlementReceiptStore(receiptDir)
		testutil.FailErr(t, "store2", err)

		release1, err := store1.Acquire(t.Context(), "shared-exec-id")
		testutil.FailErr(t, "store1 acquire", err)

		contended := make(chan struct{}, 1)
		store2.OnLockContention = func(string) {
			select {
			case contended <- struct{}{}:
			default:
			}
		}

		cancelCtx, cancel := context.WithCancel(t.Context())
		defer cancel()
		acquireErr := make(chan error, 1)
		go func() {
			rel, err := store2.Acquire(cancelCtx, "shared-exec-id")
			if err == nil {
				rel()
			}
			acquireErr <- err
		}()

		select {
		case <-contended:
			// Observed real OS-level lock contention on store2; now cancel explicitly.
			cancel()
		case err := <-acquireErr:
			release1()
			t.Fatalf("second independent store returned before contention was observed: err=%v", err)
		}

		if err := <-acquireErr; !errors.Is(err, context.Canceled) {
			release1()
			t.Fatalf("expected context.Canceled after explicit cancel under contention, got %v", err)
		}

		release1()
		store2.OnLockContention = nil
		release2, err := store2.Acquire(t.Context(), "shared-exec-id")
		testutil.FailErr(t, "store2 acquire after release", err)
		release2()
	})
}
