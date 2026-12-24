package portablepython_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/portablepython/settlementtest"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/testutil"
	_ "modernc.org/sqlite"
)

func queryInt64(t *testing.T, dbPath, query string) int64 {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath+"?mode=ro")
	testutil.FailErr(t, "open db", err)
	defer func() { _ = db.Close() }()
	var n int64
	testutil.FailErr(t, "query "+query, db.QueryRowContext(t.Context(), query).Scan(&n))
	return n
}

// TestSettlementFaultInjectionAtEveryStep exercises fault injection at each
// settlement step (revalidate, compute, preflight, approve, import, commit,
// overlay_publish) and verifies the durable receipt and database generation,
// including crash between DB commit and overlay publish followed by outbox
// recovery on restart.
func TestSettlementFaultInjectionAtEveryStep(t *testing.T) {
	preCommitSteps := []string{"revalidate", "compute", "preflight", "approve", "import", "commit"}
	for _, step := range preCommitSteps {
		t.Run("crash_at_"+step, func(t *testing.T) {
			s := newStagedDatabase(t, true, "CREATE TABLE notes(k INTEGER PRIMARY KEY, v TEXT); INSERT INTO notes VALUES(1,'a')")
			receipts := settlementtest.Open(t, t.TempDir())
			memStore := pythondocuments.NewMemoryDocumentStore()
			svc := newRealPortablePythonService(t)
			name := s.databases.Order[0]
			beforeGen := queryInt64(t, s.committed, "SELECT generation FROM howl_owner WHERE id=1")

			s.databases.SettlementStore = receipts
			s.databases.StepHook = func(_ context.Context, current string) error {
				if current == step {
					return fmt.Errorf("injected crash at %s", step)
				}
				return nil
			}

			resp, err := svc.ExecuteTool(t.Context(), portablepython.ToolRequest{
				ExecutionID: "fault-" + step,
				RawArgs: map[string]any{"code": `
import os, sqlite3
db = sqlite3.connect(os.environ['db'] + '/` + name + `')
db.execute("INSERT INTO notes VALUES(2,'b')")
db.commit()
db.close()
with open("/workspace/out.txt", "w") as f:
    f.write("hello")
`},
				CallID:     "fault-" + step,
				Actor:      "coordinator",
				View:       "primary",
				Surface:    "agent",
				Store:      memStore,
				RootSpecs:  []pythondocuments.RootSpec{{ID: "default", Label: "workspace", GuestPath: "/workspace", Default: true}},
				Settlement: portablepython.SettlementOptions{Store: receipts},
				Databases: portablepython.DatabaseAccess{Open: func(context.Context, string) (portablepython.Databases, error) {
					return s.databases, nil
				}},
			})
			testutil.FailErr(t, "execute", err)
			if resp.CleanCompletion {
				t.Fatalf("expected unclean completion on injected crash at %s", step)
			}
			// Nothing published: generation unchanged, file absent.
			if gotGen := queryInt64(t, s.committed, "SELECT generation FROM howl_owner WHERE id=1"); gotGen != beforeGen {
				t.Fatalf("generation bumped despite crash at %s: got %d want %d", step, gotGen, beforeGen)
			}
			if _, errno := memStore.StatDocument(t.Context(), pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "default", RelPath: "out.txt"}); errno != pythonruntime.ErrnoENOENT {
				t.Fatalf("file published despite crash at %s: errno=%v", step, errno)
			}
			dec, ok, err := receipts.Load(t.Context(), "fault-"+step)
			testutil.FailErr(t, "load receipt", err)
			if !ok || dec.Decision != portablepython.DatabaseRefused {
				t.Fatalf("expected durable refused receipt at %s, got ok=%t dec=%+v", step, ok, dec)
			}
		})
	}

	// Crash between step 5 (DB commit) and step 6 (overlay publish):
	// the database commit stands, the settlement reports overlay_pending, and a
	// restart publishes the file once.
	t.Run("crash_between_db_commit_and_overlay_publish", func(t *testing.T) {
		s := newStagedDatabase(t, true, "CREATE TABLE notes(k INTEGER PRIMARY KEY, v TEXT); INSERT INTO notes VALUES(1,'a')")
		receiptDir := t.TempDir()
		receipts := settlementtest.Open(t, receiptDir)
		memStore := pythondocuments.NewMemoryDocumentStore()
		svc := newRealPortablePythonService(t)
		name := s.databases.Order[0]
		beforeGen := queryInt64(t, s.committed, "SELECT generation FROM howl_owner WHERE id=1")

		s.databases.SettlementStore = receipts
		s.databases.StepHook = func(_ context.Context, current string) error {
			if current == "overlay_publish" {
				return errors.New("simulated host crash before overlay publish")
			}
			return nil
		}

		execID := "crash-step5-6"
		resp, err := svc.ExecuteTool(t.Context(), portablepython.ToolRequest{
			ExecutionID: execID,
			RawArgs: map[string]any{"code": `
import os, sqlite3
db = sqlite3.connect(os.environ['db'] + '/` + name + `')
db.execute("INSERT INTO notes VALUES(2,'committed')")
db.commit()
db.close()
with open("/workspace/out.txt", "w") as f:
    f.write("from-settlement")
`},
			CallID:     execID,
			Actor:      "coordinator",
			View:       "primary",
			Surface:    "agent",
			Store:      memStore,
			RootSpecs:  []pythondocuments.RootSpec{{ID: "default", Label: "workspace", GuestPath: "/workspace", Default: true}},
			Settlement: portablepython.SettlementOptions{Store: receipts},
			Databases: portablepython.DatabaseAccess{Open: func(context.Context, string) (portablepython.Databases, error) {
				return s.databases, nil
			}},
		})
		testutil.FailErr(t, "execute", err)
		if resp.Databases == nil || !resp.Databases.OverlayPending || resp.Databases.Outcome != portablepython.DatabaseOverlayPending {
			t.Fatalf("expected overlay_pending outcome, got %+v", resp.Databases)
		}
		// Root commit stands!
		if gotGen := queryInt64(t, s.committed, "SELECT generation FROM howl_owner WHERE id=1"); gotGen != beforeGen+1 {
			t.Fatalf("root commit lost: gen=%d want %d", gotGen, beforeGen+1)
		}
		if got := settlementtest.Contents(t, receiptDir, execID); got != 1 {
			t.Fatalf("expected 1 pending file change, got %d", got)
		}
		// File not published yet.
		if _, errno := memStore.StatDocument(t.Context(), pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "default", RelPath: "out.txt"}); errno != pythonruntime.ErrnoENOENT {
			t.Fatalf("expected file absent before recovery, errno=%v", errno)
		}

		// Simulate restart: open the settlements again and finish.
		reopenedReceipts := settlementtest.Open(t, receiptDir)
		updated, err := portablepython.FinishFileChanges(t.Context(), reopenedReceipts, execID, memStore, nil)
		testutil.FailErr(t, "retry pending overlay", err)
		if updated.Decision != portablepython.DatabasePublished {
			t.Fatalf("expected published after recovery, got %+v", updated)
		}
		snap, errno := memStore.ReadDocument(t.Context(), pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "default", RelPath: "out.txt"})
		if errno != 0 || string(snap.Bytes) != "from-settlement" {
			t.Fatalf("expected out.txt='from-settlement', got errno=%v bytes=%q", errno, string(snap.Bytes))
		}
		if got := settlementtest.Contents(t, receiptDir, execID); got != 0 {
			t.Fatalf("%d file changes kept their content after recovery", got)
		}
	})
}

// TestOverlayConflictAfterDBCommitProducesPartialSettlementWithRestore verifies
// that a destination file changed after preflight is NEVER overwritten, and the
// settlement ends as a typed partial_settlement naming the committed database
// receipt and offering restore.
func TestOverlayConflictAfterDBCommitProducesPartialSettlementWithRestore(t *testing.T) {
	s := newStagedDatabase(t, true, "CREATE TABLE notes(k INTEGER PRIMARY KEY, v TEXT); INSERT INTO notes VALUES(1,'orig')")
	receipts := settlementtest.Open(t, t.TempDir())
	memStore := pythondocuments.NewMemoryDocumentStore()
	target := pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "default", RelPath: "doc.txt"}
	_, err := memStore.PublishWrite(t.Context(), pythondocuments.PublishWriteRequest{
		Target: target, BaseRevision: pythondocuments.DocumentRevision{RootID: "default", Absent: true}, Bytes: []byte("v1"), Mode: 0o600, Create: true,
	})
	testutil.FailErr(t, "seed doc", err)

	svc := newRealPortablePythonService(t)
	name := s.databases.Order[0]
	s.databases.SettlementStore = receipts
	s.databases.AdmitWrite = func(context.Context, string, shell.Write) error { return nil }
	// Mutate doc.txt right before step 6 (after preflight and DB commit!) to simulate concurrent file change.
	s.databases.StepHook = func(ctx context.Context, step string) error {
		if step == "overlay_publish" {
			snap, _ := memStore.StatDocument(ctx, target)
			_, err := memStore.PublishWrite(ctx, pythondocuments.PublishWriteRequest{
				Target: target, BaseRevision: snap.Revision, Bytes: []byte("external-v2"), Mode: 0o600,
			})
			return err
		}
		return nil
	}

	resp, err := svc.ExecuteTool(t.Context(), portablepython.ToolRequest{
		ExecutionID: "partial-conflict-1",
		RawArgs: map[string]any{"code": `
import os, sqlite3
db = sqlite3.connect(os.environ['db'] + '/` + name + `')
db.execute("DELETE FROM notes WHERE k=1")
db.commit()
db.close()
with open("/workspace/doc.txt", "r") as f:
    _ = f.read()
with open("/workspace/doc.txt", "w") as f:
    f.write("python-v2")
`},
		CallID:     "partial-conflict-1",
		Actor:      "coordinator",
		View:       "primary",
		Surface:    "agent",
		Store:      memStore,
		RootSpecs:  []pythondocuments.RootSpec{{ID: "default", Label: "workspace", GuestPath: "/workspace", Default: true}},
		Settlement: portablepython.SettlementOptions{Store: receipts},
		Databases: portablepython.DatabaseAccess{Open: func(context.Context, string) (portablepython.Databases, error) {
			return s.databases, nil
		}},
	})
	testutil.FailErr(t, "execute", err)
	if resp.Databases == nil || resp.Databases.Outcome != portablepython.DatabasePartialSettlement || !resp.Databases.RestoreAvailable {
		t.Fatalf("expected partial_settlement with restore available, got %+v", resp.Databases)
	}
	// External file was NEVER overwritten!
	snap, errno := memStore.ReadDocument(t.Context(), target)
	if errno != 0 || string(snap.Bytes) != "external-v2" {
		t.Fatalf("external file overwritten: errno=%v bytes=%q", errno, string(snap.Bytes))
	}
	// DB commit stood and can be restored with host-only shell.Restore!
	if got := queryInt64(t, s.committed, "SELECT count(*) FROM notes"); got != 0 {
		t.Fatalf("expected 0 rows in committed DB before restore, got %d", got)
	}
	restoreGen := resp.Databases.RootOutcomes[0].RestoreGeneration
	_, err = shell.Restore(t.Context(), shell.Invocation{
		Args:        []string{s.databases.Roots[name]},
		Broker:      s.databases.Broker,
		Budget:      s.databases.Budget,
		OperationID: "restore-partial-1",
		AdmitWrite:  func(context.Context, shell.Write) error { return nil },
	}, restoreGen)
	testutil.FailErr(t, "restore", err)
	if got := queryInt64(t, s.committed, "SELECT count(*) FROM notes"); got != 1 {
		t.Fatalf("expected 1 row after host restore, got %d", got)
	}
}

// TestFileOnlyCallDurableReceiptAndIdempotentRetry verifies that a file-only
// call leaves one durable decision on the receipt, recovers from a crash at
// overlay_publish, and a retry with the same ExecutionID reads the durable
// decision instead of running the call twice.
func TestFileOnlyCallDurableReceiptAndIdempotentRetry(t *testing.T) {
	receipts := settlementtest.Open(t, t.TempDir())
	memStore := pythondocuments.NewMemoryDocumentStore()
	svc := newRealPortablePythonService(t)

	execID := "file-only-1"
	runCount := 0
	// First attempt crashes right before overlay publish.
	resp, err := svc.ExecuteTool(t.Context(), portablepython.ToolRequest{
		ExecutionID: execID,
		RawArgs: map[string]any{"code": `
with open("/workspace/only.txt", "w") as f:
    f.write("once")
`},
		CallID:    execID,
		Actor:     "coordinator",
		View:      "primary",
		Surface:   "agent",
		Store:     memStore,
		RootSpecs: []pythondocuments.RootSpec{{ID: "default", Label: "workspace", GuestPath: "/workspace", Default: true}},
		Settlement: portablepython.SettlementOptions{
			Store: receipts,
			StepHook: func(_ context.Context, step string) error {
				if step == "overlay_publish" {
					runCount++
					return errors.New("crash before file-only publish")
				}
				return nil
			},
		},
	})
	testutil.FailErr(t, "first attempt", err)
	if resp.Databases == nil || !resp.Databases.OverlayPending {
		t.Fatalf("expected overlay_pending on crash, got %+v", resp.Databases)
	}

	// Retry with same ExecutionID: makes the change once without running Python again.
	retryResp, err := svc.ExecuteTool(t.Context(), portablepython.ToolRequest{
		ExecutionID: execID,
		RawArgs: map[string]any{"code": `
with open("/workspace/only.txt", "w") as f:
    f.write("SHOULD_NOT_RUN_TWICE")
`},
		CallID:     execID,
		Actor:      "coordinator",
		View:       "primary",
		Surface:    "agent",
		Store:      memStore,
		RootSpecs:  []pythondocuments.RootSpec{{ID: "default", Label: "workspace", GuestPath: "/workspace", Default: true}},
		Settlement: portablepython.SettlementOptions{Store: receipts},
	})
	testutil.FailErr(t, "retry", err)
	if !retryResp.CleanCompletion || retryResp.Databases == nil || retryResp.Databases.Outcome != portablepython.DatabasePublished {
		t.Fatalf("expected published on retry, got clean=%t db=%+v", retryResp.CleanCompletion, retryResp.Databases)
	}
	snap, errno := memStore.ReadDocument(t.Context(), pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "default", RelPath: "only.txt"})
	if errno != 0 || string(snap.Bytes) != "once" {
		t.Fatalf("file-only retry re-executed or lost bytes: errno=%v bytes=%q", errno, string(snap.Bytes))
	}

	// Second retry with same ExecutionID: reads terminal receipt, does not overwrite!
	retry2, err := svc.ExecuteTool(t.Context(), portablepython.ToolRequest{
		ExecutionID: execID,
		RawArgs: map[string]any{"code": `
with open("/workspace/only.txt", "w") as f:
    f.write("SECOND_RETRY_MUST_NOT_RUN")
`},
		CallID:     execID,
		Actor:      "coordinator",
		View:       "primary",
		Surface:    "agent",
		Store:      memStore,
		RootSpecs:  []pythondocuments.RootSpec{{ID: "default", Label: "workspace", GuestPath: "/workspace", Default: true}},
		Settlement: portablepython.SettlementOptions{Store: receipts},
	})
	testutil.FailErr(t, "second retry", err)
	if !retry2.CleanCompletion {
		t.Fatalf("expected clean completion from cached receipt")
	}
	snap, errno = memStore.ReadDocument(t.Context(), pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "default", RelPath: "only.txt"})
	if errno != 0 || string(snap.Bytes) != "once" {
		t.Fatalf("second retry mutated file: errno=%v bytes=%q", errno, string(snap.Bytes))
	}
	if runCount != 1 {
		t.Fatalf("expected 1 execution, got %d", runCount)
	}
}

func setupMultiRootStaged(t *testing.T, reverseOrder bool) (string, *workspace.Frame, shell.Broker, relation.Budget, []string, map[string]string, map[string]bool, []string, map[string]string) {
	t.Helper()
	private, dir := t.TempDir(), t.TempDir()
	reg := &stagedRegistry{inv: workspace.Inventory{
		Scope: workspace.Scope{Project: "project", Session: "multi", Actor: "coordinator"},
		Roots: []workspace.Root{
			{ID: "root-A", Label: "alpha", Authority: "v1", Visible: true},
			{ID: "root-B", Label: "beta", Authority: "v1", Visible: true},
		},
	}}
	d := workspace.NewDirectory(private, nil)
	t.Cleanup(func() { testutil.FailErr(t, "close directory", d.Close()) })
	frame, err := d.Capture(t.Context(), reg, reg.inv.Scope)
	testutil.FailErr(t, "capture", err)
	b, err := frame.StoredBroker(dir, true, func(context.Context, string, string) (relation.Source, io.Closer, error) {
		return &guestAuthority{}, closeFunc(func() error { return nil }), nil
	})
	testutil.FailErr(t, "broker", err)
	budget := &guestAuthority{}
	entries := frame.Entries()
	if len(entries) != 2 {
		t.Fatalf("expected 2 entries, got %d", len(entries))
	}
	if reverseOrder {
		entries[0], entries[1] = entries[1], entries[0]
	}
	rootsMap := map[string]string{}
	writableMap := map[string]bool{}
	committedPaths := map[string]string{}
	var order, keys []string
	for _, e := range entries {
		op := filepath.Join(dir, e.Name)
		rootsMap[e.Name] = op
		writableMap[e.Name] = true
		order = append(order, e.Name)
		keys = append(keys, e.Key)
		r, err := shell.Run(t.Context(), shell.Invocation{
			Args:   []string{op, "CREATE TABLE t(id INTEGER PRIMARY KEY, v TEXT); INSERT INTO t VALUES(1,'seed')"},
			Broker: b, Budget: budget, OperationID: "seed-" + e.Name,
			AdmitWrite: func(context.Context, shell.Write) error { return nil },
		})
		if err != nil || r.Status != 0 {
			t.Fatalf("seed %s: %+v %v", e.Name, r, err)
		}
		committedPaths[e.Name] = filepath.Join(private, e.Key+".sqlite")
	}
	return private, frame, b, budget, order, rootsMap, writableMap, keys, committedPaths
}

// A refusal known before the first import leaves every root unchanged, in either
// order. A conflict that appears during the imports keeps the roots already
// saved.
func TestMultiRootWholeCallPreflightAndCommitTimeFailure(t *testing.T) {
	// 1. Knowable approval denial on the second root in BOTH root orders leaves
	// ALL generations and files unchanged.
	for _, tc := range []struct {
		name    string
		reverse bool
	}{
		{name: "order_AB_deny_second", reverse: false},
		{name: "order_BA_deny_second", reverse: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			private, frame, b, budget, order, rootsMap, writableMap, keys, committedPaths := setupMultiRootStaged(t, tc.reverse)
			firstName, secondName := order[0], order[1]
			beforeGen0 := queryInt64(t, committedPaths[firstName], "SELECT generation FROM howl_owner WHERE id=1")
			beforeGen1 := queryInt64(t, committedPaths[secondName], "SELECT generation FROM howl_owner WHERE id=1")
			receipts := settlementtest.Open(t, t.TempDir())
			memStore := pythondocuments.NewMemoryDocumentStore()
			svc := newRealPortablePythonService(t)

			resp, err := svc.ExecuteTool(t.Context(), portablepython.ToolRequest{
				ExecutionID: "multi-preflight-deny-" + tc.name,
				RawArgs: map[string]any{"code": `
import os, sqlite3
for name in ("` + firstName + `", "` + secondName + `"):
    db = sqlite3.connect(os.environ['db'] + '/' + name)
    db.execute("DELETE FROM t WHERE id=1")
    db.commit()
    db.close()
with open("/workspace/m.txt", "w") as f:
    f.write("must-not-publish")
`},
				CallID:     "multi-preflight-deny-" + tc.name,
				Actor:      "coordinator",
				View:       "primary",
				Surface:    "agent",
				Store:      memStore,
				RootSpecs:  []pythondocuments.RootSpec{{ID: "default", Label: "workspace", GuestPath: "/workspace", Default: true}},
				Settlement: portablepython.SettlementOptions{Store: receipts},
				Databases: portablepython.DatabaseAccess{Open: func(context.Context, string) (portablepython.Databases, error) {
					return portablepython.Databases{
						Namespace: frame.Namespace(),
						Order:     order,
						Roots:     rootsMap,
						Writable:  writableMap,
						Broker:    b,
						Budget:    budget,
						Refusal:   func(err error) string { return string(shell.Kind(err)) },
						Validate: func(ctx context.Context, _ ...string) error {
							return frame.Guard(ctx, keys, func() error { return nil })
						},
						SettlementStore: receipts,
						AdmitWrite: func(_ context.Context, rootName string, _ shell.Write) error {
							if rootName == secondName {
								return errors.New("denied second root")
							}
							return nil
						},
					}, nil
				}},
			})
			testutil.FailErr(t, "execute", err)
			if resp.Databases == nil || resp.Databases.Outcome != portablepython.DatabaseRefused {
				t.Fatalf("expected whole-call refused when second root denied at preflight, got %+v", resp.Databases)
			}
			// Neither root generation changed!
			if got := queryInt64(t, committedPaths[firstName], "SELECT generation FROM howl_owner WHERE id=1"); got != beforeGen0 {
				t.Fatalf("first root %s generation bumped despite second root denial: got %d want %d", firstName, got, beforeGen0)
			}
			if got := queryInt64(t, committedPaths[secondName], "SELECT generation FROM howl_owner WHERE id=1"); got != beforeGen1 {
				t.Fatalf("second root %s generation bumped despite denial: got %d want %d", secondName, got, beforeGen1)
			}
			// File overlay was NOT published.
			if _, errno := memStore.StatDocument(t.Context(), pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "default", RelPath: "m.txt"}); errno != pythonruntime.ErrnoENOENT {
				t.Fatalf("file published despite second root denial: errno=%v", errno)
			}
			if left, err := os.ReadDir(filepath.Join(private, "staged")); err != nil || len(left) != 0 {
				t.Fatalf("staged images left behind: %v %v", left, err)
			}
		})
	}

	// 2. Genuine commit-time conflict on second root AFTER whole-call preflight
	// succeeded preserves first root with restore offered and classifies second separately,
	// also when a file the program wrote changed in the same moment.
	for _, fileChanged := range []bool{false, true} {
		t.Run(fmt.Sprintf("commit_time_conflict_on_second_root/file_changed=%t", fileChanged), func(t *testing.T) {
			private, frame, b, budget, order, rootsMap, writableMap, keys, committedPaths := setupMultiRootStaged(t, false)
			firstName, secondName := order[0], order[1]
			beforeGen0 := queryInt64(t, committedPaths[firstName], "SELECT generation FROM howl_owner WHERE id=1")
			receipts := settlementtest.Open(t, t.TempDir())
			memStore := pythondocuments.NewMemoryDocumentStore()
			target := pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "default", RelPath: "m.txt"}
			_, err := memStore.PublishWrite(t.Context(), pythondocuments.PublishWriteRequest{
				Target: target, BaseRevision: pythondocuments.DocumentRevision{RootID: "default", Absent: true}, Bytes: []byte("v1"), Mode: 0o600, Create: true,
			})
			testutil.FailErr(t, "seed file", err)
			wantFile := "v1"
			svc := newRealPortablePythonService(t)

			resp, err := svc.ExecuteTool(t.Context(), portablepython.ToolRequest{
				ExecutionID: "multi-commit-conflict",
				RawArgs: map[string]any{"code": `
import os, sqlite3
for name in ("` + firstName + `", "` + secondName + `"):
    db = sqlite3.connect(os.environ['db'] + '/' + name)
    db.execute("DELETE FROM t WHERE id=1")
    db.commit()
    db.close()
with open("/workspace/m.txt") as f:
    assert f.read() == "v1"
with open("/workspace/m.txt", "w") as f:
    f.write("must-not-publish")
`},
				CallID:     "multi-commit-conflict",
				Actor:      "coordinator",
				View:       "primary",
				Surface:    "agent",
				Store:      memStore,
				RootSpecs:  []pythondocuments.RootSpec{{ID: "default", Label: "workspace", GuestPath: "/workspace", Default: true}},
				Settlement: portablepython.SettlementOptions{Store: receipts},
				Databases: portablepython.DatabaseAccess{Open: func(context.Context, string) (portablepython.Databases, error) {
					return portablepython.Databases{
						Namespace: frame.Namespace(),
						Order:     order,
						Roots:     rootsMap,
						Writable:  writableMap,
						Broker:    b,
						Budget:    budget,
						Refusal:   func(err error) string { return string(shell.Kind(err)) },
						Validate: func(ctx context.Context, _ ...string) error {
							return frame.Guard(ctx, keys, func() error { return nil })
						},
						SettlementStore: receipts,
						AdmitWrite:      func(context.Context, string, shell.Write) error { return nil },
						StepHook: func(ctx context.Context, step string) error {
							if step == "after_db_save:"+firstName {
								// Concurrent external write bumps second root AFTER preflight and AFTER first root commits.
								r, rErr := shell.Run(ctx, shell.Invocation{
									Args:        []string{rootsMap[secondName], "INSERT INTO t VALUES(99,'concurrent')"},
									Broker:      b,
									Budget:      budget,
									OperationID: "concurrent-second-root",
									AdmitWrite:  func(context.Context, shell.Write) error { return nil },
								})
								if rErr != nil || r.Status != 0 {
									return fmt.Errorf("concurrent write failed: %+v %w", r, rErr)
								}
								if !fileChanged {
									return nil
								}
								snap, errno := memStore.StatDocument(ctx, target)
								if errno != 0 {
									return fmt.Errorf("stat file: %v", errno)
								}
								wantFile = "external-v2"
								_, wErr := memStore.PublishWrite(ctx, pythondocuments.PublishWriteRequest{Target: target, BaseRevision: snap.Revision, Bytes: []byte(wantFile), Mode: 0o600})
								return wErr
							}
							return nil
						},
					}, nil
				}},
			})
			testutil.FailErr(t, "execute", err)
			if resp.Databases == nil || resp.Databases.Outcome != portablepython.DatabasePartialSettlement || !resp.Databases.RestoreAvailable {
				t.Fatalf("expected partial_settlement with restore, got %+v", resp.Databases)
			}
			if len(resp.Databases.RootOutcomes) != 2 || resp.Databases.RootOutcomes[0].Outcome != portablepython.DatabasePublished || !resp.Databases.RootOutcomes[0].RestoreAvailable || resp.Databases.RootOutcomes[1].Outcome != portablepython.DatabaseRefused {
				t.Fatalf("unexpected per-root outcomes: %+v", resp.Databases.RootOutcomes)
			}
			if got := queryInt64(t, committedPaths[firstName], "SELECT generation FROM howl_owner WHERE id=1"); got != beforeGen0+1 {
				t.Fatalf("first root did not commit: gen=%d want %d", got, beforeGen0+1)
			}
			if got := queryInt64(t, committedPaths[secondName], "SELECT count(*) FROM t WHERE id IN (1, 99)"); got != 2 {
				t.Fatalf("second root lost a row it should keep: %d of 2", got)
			}
			if snap, errno := memStore.ReadDocument(t.Context(), target); errno != 0 || string(snap.Bytes) != wantFile {
				t.Fatalf("file written after the second root failed: errno=%v bytes=%q want %q", errno, snap.Bytes, wantFile)
			}
			if resp.Settlement != nil && len(resp.Settlement.Published) != 0 {
				t.Fatalf("report names files that were not written: %+v", resp.Settlement.Published)
			}
			if left, err := os.ReadDir(filepath.Join(private, "staged")); err != nil || len(left) != 0 {
				t.Fatalf("staged images left behind: %v %v", left, err)
			}
		})
	}
}

// TestUncleanSettlementDiscardsStagedAndReportsIt verifies that an unhandled
// guest exception discards staged DB changes and file overlay without bumping
// destination generation.
func TestUncleanSettlementDiscardsStagedAndReportsIt(t *testing.T) {
	s := newStagedDatabase(t, true, "CREATE TABLE notes(k INTEGER PRIMARY KEY, v TEXT); INSERT INTO notes VALUES(1,'a')")
	beforeGen := queryInt64(t, s.committed, "SELECT generation FROM howl_owner WHERE id=1")
	resp := s.run(t, `
db = sqlite3.connect(PATH)
db.execute("INSERT INTO notes VALUES(2,'staged-before-crash')")
db.commit()
db.close()
raise RuntimeError("boom")
`)
	if resp.CleanCompletion || resp.ExitCode == 0 {
		t.Fatalf("expected unclean exit, got clean=%t exit=%d", resp.CleanCompletion, resp.ExitCode)
	}
	if resp.Databases == nil || resp.Databases.Outcome != portablepython.DatabaseDiscarded || resp.Databases.Roots != 1 {
		t.Fatalf("expected discarded outcome for 1 root, got %+v", resp.Databases)
	}
	if gotGen := queryInt64(t, s.committed, "SELECT generation FROM howl_owner WHERE id=1"); gotGen != beforeGen {
		t.Fatalf("generation bumped on unclean exit: got %d want %d", gotGen, beforeGen)
	}
}

// TestFileOnlySettlementCleanConflictAndDiscard exercises the file-only
// settlement adapter across clean publish, no-op completion, preflight
// conflict refusal, and unclean discard.
func TestFileOnlySettlementCleanConflictAndDiscard(t *testing.T) {
	receipts := settlementtest.Open(t, t.TempDir())
	memStore := pythondocuments.NewMemoryDocumentStore()
	target := pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "default", RelPath: "shared.txt"}
	_, err := memStore.PublishWrite(t.Context(), pythondocuments.PublishWriteRequest{
		Target: target, BaseRevision: pythondocuments.DocumentRevision{RootID: "default", Absent: true}, Bytes: []byte("v1"), Mode: 0o600, Create: true,
	})
	testutil.FailErr(t, "seed file", err)
	svc := newRealPortablePythonService(t)
	specs := []pythondocuments.RootSpec{{ID: "default", Label: "workspace", GuestPath: "/workspace", Default: true}}

	// 1. Clean publish records a terminal published receipt and updates the store.
	resp, err := svc.ExecuteTool(t.Context(), portablepython.ToolRequest{
		ExecutionID: "file-only-clean",
		RawArgs:     map[string]any{"code": `open("/workspace/created.txt", "w").write("hello")`},
		CallID:      "file-only-clean",
		Actor:       "coordinator",
		View:        "primary",
		Surface:     "agent",
		Store:       memStore,
		RootSpecs:   specs,
		Settlement:  portablepython.SettlementOptions{Store: receipts},
	})
	testutil.FailErr(t, "clean file-only", err)
	if !resp.CleanCompletion || resp.Databases == nil || resp.Databases.Outcome != portablepython.DatabasePublished {
		t.Fatalf("expected published file-only outcome, got clean=%t db=%+v", resp.CleanCompletion, resp.Databases)
	}
	got, errno := memStore.ReadDocument(t.Context(), pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "default", RelPath: "created.txt"})
	if errno != 0 || string(got.Bytes) != "hello" {
		t.Fatalf("expected published file, got errno=%v bytes=%q", errno, string(got.Bytes))
	}

	// 2. No-op clean run completes without writing a failure.
	noopResp, err := svc.ExecuteTool(t.Context(), portablepython.ToolRequest{
		ExecutionID: "file-only-noop",
		RawArgs:     map[string]any{"code": `print("ok")`},
		CallID:      "file-only-noop",
		Actor:       "coordinator",
		View:        "primary",
		Surface:     "agent",
		Store:       memStore,
		RootSpecs:   specs,
		Settlement:  portablepython.SettlementOptions{Store: receipts},
	})
	testutil.FailErr(t, "noop file-only", err)
	if !noopResp.CleanCompletion {
		t.Fatalf("expected clean no-op completion, got %+v", noopResp)
	}

	// 3. Preflight conflict refuses without overwriting external edits.
	conflictResp, err := svc.ExecuteTool(t.Context(), portablepython.ToolRequest{
		ExecutionID: "file-only-preflight-conflict",
		RawArgs: map[string]any{"code": `
_ = open("/workspace/shared.txt").read()
open("/workspace/shared.txt", "w").write("python-stale")
`},
		CallID:    "file-only-preflight-conflict",
		Actor:     "coordinator",
		View:      "primary",
		Surface:   "agent",
		Store:     memStore,
		RootSpecs: specs,
		Settlement: portablepython.SettlementOptions{
			Store: receipts,
			StepHook: func(ctx context.Context, step string) error {
				if step == "preflight" {
					snap, _ := memStore.StatDocument(ctx, target)
					_, wErr := memStore.PublishWrite(ctx, pythondocuments.PublishWriteRequest{
						Target: target, BaseRevision: snap.Revision, Bytes: []byte("external-v2"), Mode: 0o600,
					})
					return wErr
				}
				return nil
			},
		},
	})
	testutil.FailErr(t, "preflight conflict", err)
	if conflictResp.Databases == nil || conflictResp.Databases.Outcome != portablepython.DatabaseRefused || conflictResp.Databases.Reason != "file_conflict" {
		t.Fatalf("expected file_conflict refusal, got %+v", conflictResp.Databases)
	}
	after, errno := memStore.ReadDocument(t.Context(), target)
	if errno != 0 || string(after.Bytes) != "external-v2" {
		t.Fatalf("external edit overwritten: errno=%v bytes=%q", errno, string(after.Bytes))
	}

	// 4. Unclean exit discards staged file writes.
	discardResp, err := svc.ExecuteTool(t.Context(), portablepython.ToolRequest{
		ExecutionID: "file-only-discard",
		RawArgs: map[string]any{"code": `
open("/workspace/unclean.txt", "w").write("discard")
raise RuntimeError("abort")
`},
		CallID:     "file-only-discard",
		Actor:      "coordinator",
		View:       "primary",
		Surface:    "agent",
		Store:      memStore,
		RootSpecs:  specs,
		Settlement: portablepython.SettlementOptions{Store: receipts},
	})
	testutil.FailErr(t, "unclean file-only", err)
	if discardResp.CleanCompletion {
		t.Fatal("expected unclean exit")
	}
	if _, errno := memStore.StatDocument(t.Context(), pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "default", RelPath: "unclean.txt"}); errno != pythonruntime.ErrnoENOENT {
		t.Fatalf("unclean file published: errno=%v", errno)
	}
}

// TestMixedCallPreflightFileConflictRefusesBeforeDatabasePublish verifies that
// a file-overlay conflict detected during step-3 preflight refuses the entire
// mixed call before any database root is imported or bumped.
func TestMixedCallPreflightFileConflictRefusesBeforeDatabasePublish(t *testing.T) {
	s := newStagedDatabase(t, true, "CREATE TABLE notes(k INTEGER PRIMARY KEY, v TEXT); INSERT INTO notes VALUES(1,'seed')")
	beforeGen := queryInt64(t, s.committed, "SELECT generation FROM howl_owner WHERE id=1")
	receipts := settlementtest.Open(t, t.TempDir())
	memStore := pythondocuments.NewMemoryDocumentStore()
	target := pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "default", RelPath: "doc.txt"}
	_, err := memStore.PublishWrite(t.Context(), pythondocuments.PublishWriteRequest{
		Target: target, BaseRevision: pythondocuments.DocumentRevision{RootID: "default", Absent: true}, Bytes: []byte("v1"), Mode: 0o600, Create: true,
	})
	testutil.FailErr(t, "seed file", err)
	svc := newRealPortablePythonService(t)
	name := s.databases.Order[0]
	s.databases.SettlementStore = receipts
	s.databases.StepHook = func(ctx context.Context, step string) error {
		if step == "preflight" {
			snap, _ := memStore.StatDocument(ctx, target)
			_, wErr := memStore.PublishWrite(ctx, pythondocuments.PublishWriteRequest{
				Target: target, BaseRevision: snap.Revision, Bytes: []byte("external-v2"), Mode: 0o600,
			})
			return wErr
		}
		return nil
	}

	resp, err := svc.ExecuteTool(t.Context(), portablepython.ToolRequest{
		ExecutionID: "mixed-preflight-conflict",
		RawArgs: map[string]any{"code": `
import os, sqlite3
db = sqlite3.connect(os.environ['db'] + '/` + name + `')
db.execute("INSERT INTO notes VALUES(2,'must-not-publish')")
db.commit()
db.close()
_ = open("/workspace/doc.txt").read()
open("/workspace/doc.txt", "w").write("python-stale")
`},
		CallID:     "mixed-preflight-conflict",
		Actor:      "coordinator",
		View:       "primary",
		Surface:    "agent",
		Store:      memStore,
		RootSpecs:  []pythondocuments.RootSpec{{ID: "default", Label: "workspace", GuestPath: "/workspace", Default: true}},
		Settlement: portablepython.SettlementOptions{Store: receipts},
		Databases:  portablepython.DatabaseAccess{Open: func(context.Context, string) (portablepython.Databases, error) { return s.databases, nil }},
	})
	testutil.FailErr(t, "mixed preflight conflict", err)
	if resp.Databases == nil || resp.Databases.Outcome != portablepython.DatabaseRefused || resp.Databases.Reason != "file_conflict" {
		t.Fatalf("expected file_conflict refusal, got %+v", resp.Databases)
	}
	if gotGen := queryInt64(t, s.committed, "SELECT generation FROM howl_owner WHERE id=1"); gotGen != beforeGen {
		t.Fatalf("database generation bumped despite preflight file conflict: got %d want %d", gotGen, beforeGen)
	}
	if got := queryInt64(t, s.committed, "SELECT count(*) FROM notes"); got != 1 {
		t.Fatalf("database row published despite preflight file conflict: count=%d", got)
	}
}
