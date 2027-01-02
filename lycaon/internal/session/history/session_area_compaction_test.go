package history

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/session/limits/limitstest"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestCompactionSessionInfoResolvesParentChildAndMissingAreas(t *testing.T) {
	ctx := t.Context()
	cfg := compaction.DefaultCompactionConfig()
	cfg = limitstest.Budget(t, cfg, limitstest.Window{Tokens: 131072, TargetPct: 1})
	cfg.KeepRecentMessages = 1
	m, data := newCompactionManager(t, cfg)

	folders := scratch.New(t.TempDir())
	folders.BindNames(data.Sessions)
	m.SetScratch(folders)

	parent, err := data.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create parent", err)
	worker, err := data.Sessions.CreateChild(ctx, parent, api.SpawnChildRequest{AgentType: "implementer"})
	testutil.FailErr(t, "create worker", err)

	parentAreas, err := folders.SessionAreasFor(ctx, parent.ID)
	testutil.FailErr(t, "parent areas", err)
	workerAreas, err := folders.SessionAreasFor(ctx, worker.ID)
	testutil.FailErr(t, "worker areas", err)

	parentRel, ok := parentAreas.ToOutsideRel("$scratch/parent.json")
	if !ok {
		t.Fatalf("parent ToOutsideRel failed: %+v", parentAreas)
	}
	workerRel, ok := workerAreas.ToOutsideRel("$scratch/worker.json")
	if !ok {
		t.Fatalf("worker ToOutsideRel failed: %+v", workerAreas)
	}

	padding := strings.Repeat("compaction detail ", 400)
	msgs := []api.Message{
		{ID: "u1", Ord: 1, Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "Summarize outputs"},
		{
			ID: "p1", Ord: 2, Role: api.MessageRoleTool,
			Content:       "Parent saved $scratch/parent.json " + padding,
			SourceContext: &api.SourceContext{Locations: []api.NavigationTarget{{ProjectID: parent.ProjectID, RootID: "outside", Path: parentRel, EntryKind: api.NavigationEntryKindFile, FileID: "fid-parent"}}},
		},
		{
			ID: "w1", Ord: 3, Role: api.MessageRoleTool,
			Content:       "Worker saved $scratch/worker.json " + padding,
			WorkerSummary: &api.WorkerSummaryMeta{ChildSessionID: worker.ID, WorkerID: "job-1"},
			SourceContext: &api.SourceContext{Locations: []api.NavigationTarget{{ProjectID: parent.ProjectID, RootID: "outside", Path: workerRel, EntryKind: api.NavigationEntryKindFile, FileID: "fid-worker"}}},
		},
		{
			ID: "m1", Ord: 4, Role: api.MessageRoleTool,
			Content:       "Missing session $scratch/lost.json " + padding,
			WorkerSummary: &api.WorkerSummaryMeta{ChildSessionID: "nonexistent-session", WorkerID: "job-2"},
		},
		{ID: "a1", Ord: 5, Role: api.MessageRoleAssistant, Content: "Latest reply referencing $scratch/parent.json and $scratch/worker.json"},
	}
	testutil.FailErr(t, "append parent messages", data.Transcript.AppendMessages(ctx, parent.ID, msgs...))

	info, err := m.sessionInfo(ctx, parent, msgs)
	testutil.FailErr(t, "m.sessionInfo failed", err)
	if info.SessionAreas != parentAreas {
		t.Fatalf("info.SessionAreas = %+v, want %+v", info.SessionAreas, parentAreas)
	}
	if info.AreasForSession == nil {
		t.Fatal("info.AreasForSession is nil")
	}
	if got := info.AreasForSession(parent.ID); got != parentAreas {
		t.Fatalf("AreasForSession(parent) = %+v, want %+v", got, parentAreas)
	}
	if got := info.AreasForSession(worker.ID); got != workerAreas {
		t.Fatalf("AreasForSession(worker) = %+v, want %+v", got, workerAreas)
	}
	if got := info.AreasForSession("nonexistent-session"); got != (projectroot.SessionAreas{}) {
		t.Fatalf("AreasForSession(missing) = %+v, want zero", got)
	}

	view := appliedView(t, m, data.Sessions, data.Transcript, data.Compaction, parent.ID)
	if len(view) == 0 {
		t.Fatal("ApplyView returned empty history")
	}
}
