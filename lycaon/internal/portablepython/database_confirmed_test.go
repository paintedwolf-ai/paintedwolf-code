package portablepython_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/recordcommitstest"
)

// TestDatabaseEffectsConfirmedOnlyCountsDirectRecordCommits verifies all four
// confirmation cells: published staged write (0), refused at publishing (0),
// discarded staged write (0), and session records write only (1).
func TestDatabaseEffectsConfirmedOnlyCountsDirectRecordCommits(t *testing.T) {
	svc := newRealPortablePythonService(t)
	var dbOnly change
	for _, shape := range changeShapes() {
		if shape.databases == 1 && len(shape.after) == 0 {
			dbOnly = shape
			break
		}
	}
	if dbOnly.databases == 0 {
		t.Fatal("no single-database change shape found")
	}

	t.Run("published", func(t *testing.T) {
		engine := newChangedChat(t, svc, dbOnly).start(t, &interruption{})
		defer engine.stop(t)
		resp, err := engine.runChange(t)
		testutil.FailErr(t, "run published", err)
		if resp.Databases == nil || resp.Databases.Outcome != portablepython.DatabasePublished {
			t.Fatalf("expected DatabasePublished, got %+v", resp.Databases)
		}
		if resp.DatabaseEffects.Confirmed != 0 {
			t.Fatalf("published staged DB commit counted in DatabaseEffects.Confirmed = %d, want 0 (already in savedDatabases)", resp.DatabaseEffects.Confirmed)
		}
	})

	t.Run("refused-at-publishing", func(t *testing.T) {
		var dbAndFile change
		for _, shape := range changeShapes() {
			if shape.databases == 1 && len(shape.after) > 0 {
				dbAndFile = shape
				break
			}
		}
		engine := newChangedChat(t, svc, dbAndFile).start(t, &interruption{})
		defer engine.stop(t)
		declined := errors.New("declined")
		engine.request.Settlement.ReviewFiles = func(context.Context, []pythondocuments.StagedFileMutation) (portablepython.FileReview, error) {
			return portablepython.FileReview{Admit: func(context.Context) error { return declined }}, nil
		}
		resp, err := engine.runChange(t)
		testutil.FailErr(t, "run refused-at-publishing", err)
		if resp.Databases == nil || resp.Databases.Outcome != portablepython.DatabaseRefused {
			t.Fatalf("expected DatabaseRefused, got %+v", resp.Databases)
		}
		if resp.DatabaseEffects.Confirmed != 0 {
			t.Fatalf("refused staged DB commit counted in DatabaseEffects.Confirmed = %d, want 0", resp.DatabaseEffects.Confirmed)
		}
	})

	t.Run("discarded", func(t *testing.T) {
		failing := dbOnly
		failing.files += "\nraise RuntimeError('discard')"
		engine := newChangedChat(t, svc, failing).start(t, &interruption{})
		defer engine.stop(t)
		resp, err := engine.runChange(t)
		testutil.FailErr(t, "run discarded", err)
		if resp.Databases == nil || resp.Databases.Outcome != portablepython.DatabaseDiscarded {
			t.Fatalf("expected DatabaseDiscarded, got %+v", resp.Databases)
		}
		if resp.DatabaseEffects.Confirmed != 0 {
			t.Fatalf("discarded staged DB commit counted in DatabaseEffects.Confirmed = %d, want 0", resp.DatabaseEffects.Confirmed)
		}
	})

	t.Run("records-only", func(t *testing.T) {
		recSvc := newRealPortablePythonService(t)
		bench := recordcommitstest.New(t, "sess-records-only")
		bench.Open()
		rootDir := t.TempDir()
		publicDir := filepath.Join(t.TempDir(), "db")
		broker := &recordsOnlyBroker{bench: bench, sessionID: "sess-records-only"}
		req := portablepython.ToolRequest{
			ExecutionID: "exec-records-only",
			SessionID:   "sess-records-only",
			CallID:      "call-records-only",
			RawArgs: map[string]any{
				"code": `import sqlite3
con = sqlite3.connect("@db/records.db")
con.execute("INSERT INTO shared_findings(summary, body) VALUES ('kept', 'b')")
con.commit()
con.close()
`,
			},
			Roots: []pythondocuments.HostRootConfig{{ID: "r1", Dir: rootDir}},
			RootSpecs: []pythondocuments.RootSpec{{
				ID:          "r1",
				Label:       "root",
				GuestPath:   "/workspace",
				PhysicalDir: filepath.ToSlash(rootDir),
				Default:     true,
			}},
			Databases: portablepython.DatabaseAccess{
				Open: func(context.Context, string) portablepython.Databases {
					return portablepython.Databases{
						Namespace:   "db",
						Order:       []string{workspace.RecordsName},
						Roots:       map[string]string{workspace.RecordsName: filepath.Join(publicDir, workspace.RecordsName)},
						Broker:      broker,
						Budget:      unlimitedBudget{},
						Validate:    func(ctx context.Context, _ ...string) error { return ctx.Err() },
						OperationID: "exec-records-only",
						ToolCallID:  "call-records-only",
						RecordRequests: &shell.RecordRequestHost{
							Store:     bench.Store,
							SessionID: "sess-records-only",
							Principal: "worker",
							Context:   recordrelations.WriteContextForegroundPython,
							Mode:      recordrelations.WriteModeNormal,
							Relations: recordcommitstest.Relations(),
							IDMinter:  bench.Mint,
						},
					}
				},
			},
		}
		resp, err := recSvc.ExecuteTool(t.Context(), req)
		testutil.FailErr(t, "run records-only", err)
		if resp.ExitCode != 0 || !resp.CleanCompletion {
			t.Fatalf("records-only failed: exit=%d clean=%v stderr=%q", resp.ExitCode, resp.CleanCompletion, resp.Stderr)
		}
		if resp.DatabaseEffects.Confirmed != 1 {
			t.Fatalf("records-only DatabaseEffects.Confirmed = %d, want 1", resp.DatabaseEffects.Confirmed)
		}
	})
}

type recordsOnlyBroker struct {
	bench     *recordcommitstest.Bench
	sessionID string
}

func (b *recordsOnlyBroker) Open(_ context.Context, _ string, _ bool) (*shell.Lease, error) {
	return &shell.Lease{
		RootID:        "records",
		ReadOnly:      true,
		New:           true,
		Memory:        true,
		Records:       true,
		RecordReaders: b.bench.Readers(),
		Reach:         recordcommitstest.Reach(b.sessionID),
		Validate:      func(context.Context) error { return nil },
		Close:         func() error { return nil },
	}, nil
}

func (*recordsOnlyBroker) Guard(_ context.Context, _ []string, fn func() error) error { return fn() }

type unlimitedBudget struct{}

func (unlimitedBudget) Reserve(context.Context, string, int64) (func(), error) {
	return func() {}, nil
}

var _ relation.Budget = unlimitedBudget{}
