//go:build integration

package toolhost

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/board"
	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testdbseed"
	repotest "github.com/lycaon/lycaon/internal/testsetup/repoinfo"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/extpackstest"
	"github.com/lycaon/lycaon/internal/testutil/testpath"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/worker/workertest"
	"github.com/lycaon/lycaon/pkg/api"
)

func boardToolFixture(t *testing.T, sessionIDs ...string) (*toolexecution.Executor, *tools.DefaultRegistry, *worker.SQLQueue) {
	t.Helper()
	root := testpath.ModuleRoot()

	rt, err := NewRuntime(RuntimeConfig{ConfigRoot: root, Catalog: extpackstest.StockCatalog(t)})
	testutil.FailErr(t, "NewRuntime failed", err)
	q, tasks := workertest.NewQueue(t, 10, testdbseed.DefaultProjectID, sessionIDs...)
	builder := &board.SnapshotBuilder{
		Tasks: tasks,
		Repo:  repotest.NewProvider(t),
	}
	if err := board.RegisterBoardTools(rt.Registry, board.ToolDeps{
		Builder: builder,
	}); err != nil {
		testutil.FailErr(t, "board.RegisterBoardTools failed", err)
	}
	return rt.Executor, rt.Registry, q
}

func TestCoordinatorProfileListsBoardTools(t *testing.T) {
	exec, _, _ := boardToolFixture(t)
	tools := tools.ListToolsForProfile(context.Background(), exec.Metadata, platform.ToolFilter{ProfileID: "coordinator"})
	names := make(map[string]bool, len(tools))
	for _, meta := range tools {
		names[meta.Name] = true
	}
	if !names["pack_board"] {
		t.Fatal("coordinator profile missing tool \"pack_board\"")
	}
}

func TestPackBoardToolReturnsEnvelope(t *testing.T) {
	_, reg, q := boardToolFixture(t, "sess-1", "sess-empty")
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module packboard\n"), 0o644); err != nil {
		testutil.FailErr(t, "write file", err)
	}
	_, err := q.Enqueue(t.Context(), api.WorkerTask{
		ParentSessionID: "sess-1",
		ProjectID:       testdbseed.DefaultProjectID,
		WorkspacePath:   dir,
		AgentType:       "implementer",
		Prompt:          "implement feature",
		Brief:           "fixture",
		Status:          api.WorkerStatusPending,
	})
	testutil.FailErr(t, "enqueue worker task", err)

	callBoard := func(sessionID string) api.BoardView {
		t.Helper()
		raw, runErr := reg.Run(context.Background(), "pack_board", map[string]any{"detail_level": "compact"}, tools.ToolContext{
			Source: tools.InvocationSource{
				Roots:        []projectroot.RootRef{{ID: "r1", Label: "root", Path: dir, IsPrimary: true}},
				ActiveRootID: "r1",
			},
			Identity: tools.InvocationIdentity{
				ProjectID: testdbseed.DefaultProjectID,
				SessionID: sessionID,
				Agent:     "coordinator",
			},
		})
		testutil.FailErr(t, "reg.Run "+sessionID, runErr)
		var view api.BoardView
		testutil.FailErr(t, "decode BoardView "+sessionID, json.Unmarshal([]byte(raw), &view))
		if view.DetailLevel != api.BoardDetailLevelCompact || view.SessionID != sessionID {
			t.Fatalf("%s: detail_level=%q session_id=%q", sessionID, view.DetailLevel, view.SessionID)
		}
		if strings.TrimSpace(view.Board) == "" || strings.TrimSpace(view.NowLine) == "" {
			t.Fatalf("%s: top-level board or now_line empty: %+v", sessionID, view)
		}
		if view.ForensicWorkers != nil {
			t.Fatalf("%s: compact board must omit forensic_workers: %+v", sessionID, view.ForensicWorkers)
		}
		return view
	}

	seeded := callBoard("sess-1")
	empty := callBoard("sess-empty")
	if !strings.Contains(seeded.Board, "Work: 1 in flight") || !strings.Contains(seeded.Board, "implementer") {
		t.Fatalf("seeded compact board did not reflect matching session task:\n%s", seeded.Board)
	}
	if strings.Contains(empty.Board, "Work:") || strings.Contains(empty.Board, "implementer") {
		t.Fatalf("empty session compact board leaked another session's task:\n%s", empty.Board)
	}
}
