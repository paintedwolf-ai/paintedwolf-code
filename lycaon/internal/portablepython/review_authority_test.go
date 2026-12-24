package portablepython_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/portablepython/settlementtest"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/testutil"
)

// TestStagedReviewPythonTransactionShapesAndTypedReceipt exercises F4 Python
// transaction shapes (context manager commit, exception inside context manager,
// executemany failing midway, destructive approval denial, and mixed DB+file
// with screened secrets) and verifies the typed review receipt on each outcome.
func TestStagedReviewPythonTransactionShapesAndTypedReceipt(t *testing.T) {
	seed := "CREATE TABLE items(id INTEGER PRIMARY KEY, name TEXT UNIQUE, val TEXT); INSERT INTO items VALUES(1,'seed','v0')"

	t.Run("context manager commit exposes approved typed review receipt", func(t *testing.T) {
		s := newStagedDatabase(t, true, seed)
		receipts := settlementtest.Open(t, t.TempDir())
		s.databases.SettlementStore = receipts
		s.databases.AdmitWrite = func(context.Context, string, shell.Write) error { return nil }

		svc := newRealPortablePythonService(t)
		name := s.databases.Order[0]
		resp, err := svc.ExecuteTool(t.Context(), portablepython.ToolRequest{
			ExecutionID: "pw03-ctx-commit",
			RawArgs: map[string]any{"code": `
import os, sqlite3
p = os.environ['db'] + '/` + name + `'
conn = sqlite3.connect(p)
with conn:
    conn.execute("INSERT INTO items VALUES(2, 'ctx_ok', 'v1')")
assert not conn.in_transaction
conn.close()
`},
			ReadOnly:  true,
			CallID:    "pw03-ctx-commit",
			Actor:     "coordinator",
			View:      "primary",
			Surface:   "agent",
			Roots:     []pythondocuments.HostRootConfig{{ID: "visible", Dir: t.TempDir()}},
			Databases: portablepython.DatabaseAccess{Open: func(context.Context, string) (portablepython.Databases, error) { return s.databases, nil }},
		})
		testutil.FailErr(t, "execute", err)
		if resp.ExitCode != 0 || resp.Databases == nil || resp.Databases.Outcome != portablepython.DatabasePublished {
			t.Fatalf("unexpected settlement: exit=%d stderr=%q db=%+v", resp.ExitCode, resp.Stderr, resp.Databases)
		}
		if len(resp.Databases.RootOutcomes) != 1 || resp.Databases.RootOutcomes[0].Review == nil {
			t.Fatalf("missing typed review receipt: %+v", resp.Databases)
		}
		rev := resp.Databases.RootOutcomes[0].Review
		if rev.Decision != shell.ReviewDecisionUnnecessary || rev.Digest == "" || rev.PriorRows["items"] != 1 || rev.ResultingRows["items"] != 2 {
			t.Fatalf("unexpected review receipt: %+v", rev)
		}
		replayed, ok, err := receipts.Load(t.Context(), "pw03-ctx-commit")
		testutil.FailErr(t, "load replay receipt", err)
		if !ok || len(replayed.RootOutcomes) != 1 || replayed.RootOutcomes[0].Review == nil || replayed.RootOutcomes[0].Review.Decision != shell.ReviewDecisionUnnecessary {
			t.Fatalf("replay did not preserve unnecessary decision: %+v", replayed)
		}
		if got := queryInt64(t, s.committed, "SELECT count(*) FROM items"); got != 2 {
			t.Fatalf("committed rows = %d, want 2", got)
		}
	})

	t.Run("exception inside context manager rolls back and publishes nothing", func(t *testing.T) {
		s := newStagedDatabase(t, true, seed)
		receipts := settlementtest.Open(t, t.TempDir())
		s.databases.SettlementStore = receipts
		var admitCalls int
		s.databases.AdmitWrite = func(context.Context, string, shell.Write) error {
			admitCalls++
			return nil
		}

		svc := newRealPortablePythonService(t)
		name := s.databases.Order[0]
		resp, err := svc.ExecuteTool(t.Context(), portablepython.ToolRequest{
			ExecutionID: "pw03-ctx-exc",
			RawArgs: map[string]any{"code": `
import os, sqlite3
p = os.environ['db'] + '/` + name + `'
conn = sqlite3.connect(p)
try:
    with conn:
        conn.execute("INSERT INTO items VALUES(2, 'rolled_back', 'v1')")
        raise RuntimeError("abort_tx")
except RuntimeError:
    assert not conn.in_transaction
conn.close()
`},
			ReadOnly:  true,
			CallID:    "pw03-ctx-exc",
			Actor:     "coordinator",
			View:      "primary",
			Surface:   "agent",
			Roots:     []pythondocuments.HostRootConfig{{ID: "visible", Dir: t.TempDir()}},
			Databases: portablepython.DatabaseAccess{Open: func(context.Context, string) (portablepython.Databases, error) { return s.databases, nil }},
		})
		testutil.FailErr(t, "execute", err)
		if resp.ExitCode != 0 {
			t.Fatalf("exit=%d stderr=%q", resp.ExitCode, resp.Stderr)
		}
		if admitCalls != 0 {
			t.Fatalf("AdmitWrite called %d times for rolled-back tx, want 0", admitCalls)
		}
		if got := queryInt64(t, s.committed, "SELECT count(*) FROM items"); got != 1 {
			t.Fatalf("committed rows = %d, want 1", got)
		}
	})

	t.Run("executemany failing midway with committed prefix publishes exact prefix", func(t *testing.T) {
		s := newStagedDatabase(t, true, seed)
		receipts := settlementtest.Open(t, t.TempDir())
		s.databases.SettlementStore = receipts
		s.databases.AdmitWrite = func(context.Context, string, shell.Write) error { return nil }

		svc := newRealPortablePythonService(t)
		name := s.databases.Order[0]
		resp, err := svc.ExecuteTool(t.Context(), portablepython.ToolRequest{
			ExecutionID: "pw03-emany-midway",
			RawArgs: map[string]any{"code": `
import os, sqlite3
p = os.environ['db'] + '/` + name + `'
conn = sqlite3.connect(p)
rows = [(2, 'ok_prefix', 'v1'), (3, 'seed', 'dup_name'), (4, 'never_reached', 'v1')]
try:
    conn.executemany("INSERT INTO items VALUES(?, ?, ?)", rows)
    raise AssertionError("executemany accepted a duplicate name")
except sqlite3.IntegrityError:
    pass
conn.commit()
conn.close()
`},
			ReadOnly:  true,
			CallID:    "pw03-emany-midway",
			Actor:     "coordinator",
			View:      "primary",
			Surface:   "agent",
			Roots:     []pythondocuments.HostRootConfig{{ID: "visible", Dir: t.TempDir()}},
			Databases: portablepython.DatabaseAccess{Open: func(context.Context, string) (portablepython.Databases, error) { return s.databases, nil }},
		})
		testutil.FailErr(t, "execute", err)
		if resp.ExitCode != 0 || resp.Databases == nil || resp.Databases.Outcome != portablepython.DatabasePublished {
			t.Fatalf("unexpected settlement: exit=%d stderr=%q db=%+v", resp.ExitCode, resp.Stderr, resp.Databases)
		}
		rev := resp.Databases.RootOutcomes[0].Review
		if rev == nil || rev.Decision != shell.ReviewDecisionUnnecessary || rev.ResultingRows["items"] != 2 {
			t.Fatalf("unexpected review receipt: %+v", rev)
		}
		if rev.PriorRows["items"] != 1 || rev.Digest == "" {
			t.Fatalf("review does not describe the saved prefix: %+v", rev)
		}
		if got := queryInt64(t, s.committed, "SELECT count(*) FROM items WHERE id IN (1, 2)"); got != 2 {
			t.Fatalf("committed prefix rows = %d, want 2", got)
		}
		if got := queryInt64(t, s.committed, "SELECT count(*) FROM items"); got != 2 {
			t.Fatalf("committed rows = %d, want 2", got)
		}
	})
}

// TestStagedReviewDestructiveDenialAndMixedScreening verifies destructive
// denial receipts (with checkpoint reservation) and secret screening across
// mixed database and file-overlay settlement.
func TestStagedReviewDestructiveDenialAndMixedScreening(t *testing.T) {
	seed := "CREATE TABLE items(id INTEGER PRIMARY KEY, name TEXT UNIQUE, val TEXT); INSERT INTO items VALUES(1,'seed','v0')"

	t.Run("destructive denial exposes denied review receipt with checkpoint reserved", func(t *testing.T) {
		s := newStagedDatabase(t, true, seed)
		receipts := settlementtest.Open(t, t.TempDir())
		s.databases.SettlementStore = receipts
		s.databases.AdmitWrite = func(context.Context, string, shell.Write) error {
			return errors.New("human denied destructive write")
		}

		svc := newRealPortablePythonService(t)
		name := s.databases.Order[0]
		resp, err := svc.ExecuteTool(t.Context(), portablepython.ToolRequest{
			ExecutionID: "pw03-destructive-deny",
			RawArgs: map[string]any{"code": `
import os, sqlite3
p = os.environ['db'] + '/` + name + `'
conn = sqlite3.connect(p)
conn.execute("DELETE FROM items WHERE id=1")
conn.commit()
conn.close()
`},
			ReadOnly:  true,
			CallID:    "pw03-destructive-deny",
			Actor:     "coordinator",
			View:      "primary",
			Surface:   "agent",
			Roots:     []pythondocuments.HostRootConfig{{ID: "visible", Dir: t.TempDir()}},
			Databases: portablepython.DatabaseAccess{Open: func(context.Context, string) (portablepython.Databases, error) { return s.databases, nil }},
		})
		testutil.FailErr(t, "execute", err)
		if resp.Databases == nil || resp.Databases.Outcome != portablepython.DatabaseRefused {
			t.Fatalf("expected refused settlement, got %+v", resp.Databases)
		}
		rev := resp.Databases.RootOutcomes[0].Review
		if rev == nil || !rev.Destructive || !rev.CheckpointReserved || rev.Decision != shell.ReviewDecisionDenied {
			t.Fatalf("unexpected denied review receipt: %+v", rev)
		}
		replayed, ok, err := receipts.Load(t.Context(), "pw03-destructive-deny")
		testutil.FailErr(t, "load denied replay receipt", err)
		if !ok || len(replayed.RootOutcomes) != 1 || replayed.RootOutcomes[0].Review == nil || replayed.RootOutcomes[0].Review.Decision != shell.ReviewDecisionDenied {
			t.Fatalf("replay did not preserve denied decision: %+v", replayed)
		}
		if got := queryInt64(t, s.committed, "SELECT count(*) FROM items"); got != 1 {
			t.Fatalf("committed rows = %d after denied destructive write, want 1", got)
		}
	})

	t.Run("mixed db and file overlay screens secrets in review receipt", func(t *testing.T) {
		s := newStagedDatabase(t, true, seed)
		receipts := settlementtest.Open(t, t.TempDir())
		memStore := pythondocuments.NewMemoryDocumentStore()
		s.databases.SettlementStore = receipts
		s.databases.AdmitWrite = func(context.Context, string, shell.Write) error { return nil }

		secretToken := "ghp_Kg5FiiXSE4tj3gDONnze6GMypjsxsCu09Aq3"
		svc := newRealPortablePythonService(t)
		name := s.databases.Order[0]
		resp, err := svc.ExecuteTool(t.Context(), portablepython.ToolRequest{
			ExecutionID: "pw03-mixed-screen",
			RawArgs: map[string]any{"code": `
import os, sqlite3
p = os.environ['db'] + '/` + name + `'
conn = sqlite3.connect(p)
conn.execute("INSERT INTO items VALUES(2, 'tok', ?)", ("` + secretToken + `",))
conn.commit()
conn.close()
with open("/workspace/secret_note.txt", "w") as f:
    f.write("token=` + secretToken + `\n")
`},
			ReadOnly:  false,
			CallID:    "pw03-mixed-screen",
			Actor:     "coordinator",
			View:      "primary",
			Surface:   "agent",
			Store:     memStore,
			RootSpecs: []pythondocuments.RootSpec{{ID: "default", Label: "workspace", GuestPath: "/workspace", Default: true}},
			Databases: portablepython.DatabaseAccess{Open: func(context.Context, string) (portablepython.Databases, error) { return s.databases, nil }},
		})
		testutil.FailErr(t, "execute", err)
		if resp.ExitCode != 0 || resp.Databases == nil || resp.Databases.Outcome != portablepython.DatabasePublished {
			t.Fatalf("unexpected mixed settlement: exit=%d stderr=%q db=%+v", resp.ExitCode, resp.Stderr, resp.Databases)
		}
		rev := resp.Databases.RootOutcomes[0].Review
		if rev == nil || rev.ScreenedCount < 2 || len(rev.FileEffects) != 1 {
			t.Fatalf("expected screened review with 1 file effect, got %+v", rev)
		}
		raw, err := json.Marshal(resp.Databases)
		testutil.FailErr(t, "marshal settlement", err)
		if strings.Contains(string(raw), secretToken) {
			t.Fatalf("DatabaseSettlement JSON leaked raw secret: %s", string(raw))
		}
	})
}

// TestStagedReviewGrantNarrowedBetweenReviewAndCommit verifies that narrowing
// Validate between approval and commit refuses publication before mutating the
// destination database.
func TestStagedReviewGrantNarrowedBetweenReviewAndCommit(t *testing.T) {
	seed := "CREATE TABLE items(id INTEGER PRIMARY KEY, name TEXT); INSERT INTO items VALUES(1,'seed')"
	s := newStagedDatabase(t, true, seed)
	receipts := settlementtest.Open(t, t.TempDir())
	s.databases.SettlementStore = receipts
	s.databases.AdmitWrite = func(context.Context, string, shell.Write) error { return nil }

	var revoked atomic.Bool
	origValidate := s.databases.Validate
	s.databases.Validate = func(ctx context.Context, roots ...string) error {
		if revoked.Load() {
			return errors.New("grant narrowed after approval")
		}
		return origValidate(ctx, roots...)
	}
	s.databases.StepHook = func(_ context.Context, step string) error {
		if step == "approve" {
			// Narrow grant right after preflight approval, before CommitStaged runs.
			revoked.Store(true)
		}
		return nil
	}

	svc := newRealPortablePythonService(t)
	name := s.databases.Order[0]
	resp, err := svc.ExecuteTool(t.Context(), portablepython.ToolRequest{
		ExecutionID: "pw03-narrow-between",
		RawArgs: map[string]any{"code": `
import os, sqlite3
p = os.environ['db'] + '/` + name + `'
conn = sqlite3.connect(p)
conn.execute("INSERT INTO items VALUES(2, 'must_not_publish')")
conn.commit()
conn.close()
`},
		ReadOnly:  true,
		CallID:    "pw03-narrow-between",
		Actor:     "coordinator",
		View:      "primary",
		Surface:   "agent",
		Roots:     []pythondocuments.HostRootConfig{{ID: "visible", Dir: t.TempDir()}},
		Databases: portablepython.DatabaseAccess{Open: func(context.Context, string) (portablepython.Databases, error) { return s.databases, nil }},
	})
	testutil.FailErr(t, "execute", err)
	if resp.Databases == nil || resp.Databases.Outcome != portablepython.DatabaseRefused {
		t.Fatalf("expected refused settlement when grant narrowed, got %+v", resp.Databases)
	}
	if got := queryInt64(t, s.committed, "SELECT count(*) FROM items"); got != 1 {
		t.Fatalf("committed rows = %d after narrowed grant, want 1", got)
	}
}
