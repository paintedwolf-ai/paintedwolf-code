package workeroutcomes

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type stubSummaryLimits struct{}

func (stubSummaryLimits) Compaction(context.Context, *api.Session) compaction.CompactionConfig {
	return compaction.DefaultCompactionConfig()
}

func (stubSummaryLimits) WorkerSummaryMaxChars(context.Context, *api.Session) int {
	return compaction.DefaultCompactionConfig().MaxWorkerSummaryChars
}

type stubSummaryResources struct{}

func (stubSummaryResources) ResetRuntime(context.Context, string) error   { return nil }
func (stubSummaryResources) DisposeRuntime(context.Context, string) error { return nil }

type stubSummaryVerification struct{}

func (stubSummaryVerification) Revision(context.Context, string) (string, string) { return "", "" }
func (stubSummaryVerification) SourceVerifyCommand(context.Context, string) string {
	return ""
}
func (stubSummaryVerification) WorkerSourceRuns(context.Context, string) ([]workercompletion.WorkerInvocationReceipt, error) {
	return nil, nil
}

type stubSummaryDelivery struct{}

func (stubSummaryDelivery) Evaluate(_ context.Context, env workercompletion.WorkerCompletionEnvelope) (DeliveryResult, error) {
	return DeliveryResult{Envelope: env}, nil
}

type captureParentCards struct {
	projected []*api.WorkerSummaryMeta
}

func (c *captureParentCards) Project(_ context.Context, _, _ string, meta *api.WorkerSummaryMeta) error {
	c.projected = append(c.projected, meta)
	return nil
}

func (c *captureParentCards) ProjectOccurrence(ctx context.Context, parentID, jobID, _ string, meta *api.WorkerSummaryMeta) error {
	return c.Project(ctx, parentID, jobID, meta)
}

type stubWorkerTranscript struct {
	Transcript
	byJob map[string][]api.Message
}

func (s stubWorkerTranscript) GetWorkerJobMessages(_ context.Context, _, jobID string) ([]api.Message, error) {
	return s.byJob[jobID], nil
}

func TestSummariesAppendRetainsChildSessionAreasAndDropsUnrelatedPaths(t *testing.T) {
	ctx := t.Context()
	data := storetest.New(t, testdbseed.DefaultProjectID)
	folders := scratch.New(t.TempDir())
	folders.BindNames(data.Sessions)

	parent, err := data.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create parent", err)
	child, err := data.Sessions.CreateChild(ctx, parent, api.SpawnChildRequest{AgentType: "implementer"})
	testutil.FailErr(t, "create child", err)
	nested, err := data.Sessions.CreateChild(ctx, child, api.SpawnChildRequest{AgentType: "analyst"})
	testutil.FailErr(t, "create nested child", err)

	childAreas, err := folders.SessionAreasFor(ctx, child.ID)
	testutil.FailErr(t, "child areas", err)
	nestedAreas, err := folders.SessionAreasFor(ctx, nested.ID)
	testutil.FailErr(t, "nested areas", err)

	childRel, ok := childAreas.ToOutsideRel("$scratch/report.md")
	if !ok {
		t.Fatalf("child ToOutsideRel failed: %+v", childAreas)
	}
	nestedRel, ok := nestedAreas.ToOutsideRel("$scratch/nested.md")
	if !ok {
		t.Fatalf("nested ToOutsideRel failed: %+v", nestedAreas)
	}

	childTarget := api.NavigationTarget{ProjectID: testdbseed.DefaultProjectID, RootID: "outside", Path: childRel, EntryKind: api.NavigationEntryKindFile, FileID: "fid-child"}
	nestedTarget := api.NavigationTarget{ProjectID: testdbseed.DefaultProjectID, RootID: "outside", Path: nestedRel, EntryKind: api.NavigationEntryKindFile, FileID: "fid-nested"}
	unrelatedTarget := api.NavigationTarget{ProjectID: testdbseed.DefaultProjectID, RootID: "outside", Path: "state/scratch/other-session/secret.md", EntryKind: api.NavigationEntryKindFile, FileID: "fid-other"}

	childMsgs := []api.Message{
		{
			ID:            "c-tool",
			Role:          api.MessageRoleTool,
			WorkerID:      "job-1",
			Content:       "Wrote $scratch/report.md and @scratch/report.md and unrelated $scratch/secret.md",
			SourceContext: &api.SourceContext{Locations: []api.NavigationTarget{childTarget, unrelatedTarget}},
		},
		{
			ID:            "c-nested",
			Role:          api.MessageRoleTool,
			WorkerID:      "job-1",
			Content:       "Nested wrote $scratch/nested.md",
			WorkerSummary: &api.WorkerSummaryMeta{ChildSessionID: nested.ID, WorkerID: "job-nested"},
			SourceContext: &api.SourceContext{Locations: []api.NavigationTarget{nestedTarget}},
		},
		{
			ID:            "c-missing",
			Role:          api.MessageRoleTool,
			WorkerID:      "job-1",
			Content:       "Missing wrote $scratch/secret.md",
			WorkerSummary: &api.WorkerSummaryMeta{ChildSessionID: "missing-session", WorkerID: "job-missing"},
			SourceContext: &api.SourceContext{Locations: []api.NavigationTarget{unrelatedTarget}},
		},
	}

	cards := &captureParentCards{}
	summaries := NewSummaries(SummaryPorts{
		SessionStore:    data.Sessions,
		Deliveries:      data.Deliveries,
		TranscriptStore: stubWorkerTranscript{Transcript: data.Transcript, byJob: map[string][]api.Message{"job-1": childMsgs}},
		EvidenceStore:   data.Evidence,
		Limits:          stubSummaryLimits{},
		Verification:    stubSummaryVerification{},
		Resources:       stubSummaryResources{},
		Delivery:        stubSummaryDelivery{},
		Cards:           cards,
		Digests:         NewDigests(),
		OverlayStatus: func(_ context.Context, status api.WorkerSummaryStatus, _ *api.WorkerTask) api.WorkerSummaryStatus {
			return status
		},
		OverlayPending: func(context.Context, *api.WorkerTask) bool { return false },
	})
	summaries.SetScratch(folders)

	_, err = summaries.Append(ctx, parent.ID, SummaryInput{
		JobID:           "job-1",
		ChildSessionID:  child.ID,
		AgentType:       "implementer",
		Status:          string(api.WorkerSummaryStatusComplete),
		Summary:         "Saved $scratch/report.md, @scratch/report.md, " + filepath.Join(nestedAreas.Scratch, "nested.md") + ", and /state/scratch/other-session/secret.md.",
		ReportEvaluated: true,
	})
	testutil.FailErr(t, "Summaries.Append", err)

	if len(cards.projected) != 1 {
		t.Fatalf("projected cards = %d, want 1", len(cards.projected))
	}
	sc := cards.projected[0].SourceContext
	if sc == nil || len(sc.Locations) != 2 {
		t.Fatalf("projected SourceContext = %+v, want child and nested targets only", sc)
	}
	gotIDs := map[string]bool{}
	for _, loc := range sc.Locations {
		gotIDs[loc.FileID] = true
	}
	if !gotIDs[childTarget.FileID] || !gotIDs[nestedTarget.FileID] || gotIDs[unrelatedTarget.FileID] {
		t.Fatalf("projected FileIDs = %+v, want %q and %q only", gotIDs, childTarget.FileID, nestedTarget.FileID)
	}
}
