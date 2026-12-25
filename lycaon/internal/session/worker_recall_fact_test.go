package session_test

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestCanceledWorkerProjectionPreservesProofOnRetry(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "worker-cancellation.db")
	s := store.NewSQL(sqlDB)
	mgr := session.NewHost(s, session.Models{Client: llm.NewMockProvider(&llm.MockConfig{}), Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, t.TempDir())
	parent, err := s.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create cancellation parent", err)
	child, err := s.Sessions.CreateChild(t.Context(), parent, api.SpawnChildRequest{AgentType: "implementer"})
	testutil.FailErr(t, "create cancellation child", err)
	testdbseed.InsertWorkerJob(t, sqlDB, "job-cancel", child.ID)
	task := workeroutcomes.SummaryInput{JobID: "job-cancel", ChildSessionID: child.ID, ParentSessionID: parent.ID, AgentType: "implementer"}
	result := api.WorkerResult{Status: "canceled", Response: "canceled", Summary: "Canceled after a bounded edit", ChangeReport: &api.WorkerChangeReport{
		ChangedPaths: []string{"README.md"}, Changed: &api.ChangedPathSummary{Files: 1, Sample: []string{"README.md"}}, ReceiptCount: 1, MutationTools: []string{"edit"},
	}}
	for attempt := 0; attempt < 2; attempt++ {
		status, err := mgr.Workers.Results.ProjectResult(t.Context(), task, result)
		testutil.FailErr(t, "project cancellation result", err)
		if status != "canceled" {
			t.Fatalf("status=%s", status)
		}
	}
	messages, err := s.Transcript.GetMessages(t.Context(), parent.ID)
	testutil.FailErr(t, "read cancellation projection", err)
	if len(messages) != 3 || messages[1].Role != api.MessageRoleTool || messages[1].WorkerSummary != nil ||
		messages[2].Role != api.MessageRoleUser || messages[2].Origin != api.MessageOriginHost || messages[2].WorkerSummary == nil {
		t.Fatalf("expected one dispatch pair + single host cancellation summary after retry: %+v", messages)
	}
	meta := messages[2].WorkerSummary
	if meta.Status != api.WorkerSummaryStatusCanceled || meta.ChildSessionID != child.ID {
		t.Fatalf("cancellation identity=%+v", meta)
	}
	envelope, ok := workercompletion.ParseWorkerCompletionEnvelope(meta.Envelope)
	if !ok || envelope.State != "canceled" || envelope.Summary != result.Summary ||
		envelope.Proof.Changed == nil || envelope.Proof.Changed.Files != 1 ||
		!reflect.DeepEqual(envelope.Proof.Changed.Sample, result.ChangeReport.ChangedPaths) {
		t.Fatalf("cancellation proof=%+v parsed=%v", envelope, ok)
	}
}

func TestAppendWorkerSummarySQLStoreToolEnvelope(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "worker-summary.db")

	store := store.NewSQL(sqlDB)
	mgr := session.NewHost(store, session.Models{Client: llm.NewMockProvider(&llm.MockConfig{}), Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	ctx := context.Background()
	dir := t.TempDir()
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, dir)
	parent, err := store.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	child, err := store.Sessions.CreateChild(ctx, parent, api.SpawnChildRequest{AgentType: "implementer"})
	testutil.FailErr(t, "create child", err)

	testdbseed.InsertWorkerJob(t, sqlDB, "job-1", child.ID)
	if _, err := mgr.Workers.Summaries.Append(ctx, parent.ID, workeroutcomes.SummaryInput{
		Status:         string(api.WorkerSummaryStatusComplete),
		Summary:        "implemented feature X",
		DelegationID:   "dep-1",
		LegID:          "leg-1",
		JobID:          "job-1",
		ChildSessionID: child.ID,
		AgentType:      "implementer",
	}); err != nil {
		testutil.FailErr(t, "AppendWorkerSummary", err)
	}

	msgs, err := store.Transcript.GetMessages(ctx, parent.ID)
	testutil.FailErr(t, "GetMessages", err)
	if len(msgs) != 3 || msgs[1].Role != api.MessageRoleTool || msgs[1].WorkerSummary != nil ||
		msgs[2].Role != api.MessageRoleUser || msgs[2].Origin != api.MessageOriginHost || msgs[2].WorkerSummary == nil {
		t.Fatalf("msgs = %d want task call/tool dispatch + host summary envelope: %+v", len(msgs), msgs)
	}
	if msgs[2].WorkerSummary.WorkerID != "job-1" {
		t.Fatalf("worker_summary = %+v want job-1", msgs[2].WorkerSummary)
	}
	if !strings.Contains(msgs[2].Content, `<task`) {
		t.Fatalf("content = %q want the completion envelope as the model-facing body", msgs[2].Content)
	}
	if !strings.Contains(msgs[2].WorkerSummary.Envelope, `<task`) {
		t.Fatalf("tool envelope = %v", msgs[2].WorkerSummary)
	}
	page, err := mgr.Runner.Transcript.GetTranscriptPage(ctx, parent.ID, api.TranscriptPageQuery{Limit: 10})
	testutil.FailErr(t, "GetTranscriptPage", err)
	var projected *api.WorkerSummaryMeta
	for _, msg := range page.Messages {
		if msg.ID == msgs[1].ID {
			projected = msg.WorkerSummary
		}
	}
	if projected == nil || projected.WorkerID != "job-1" || !strings.Contains(projected.Envelope, `<task`) {
		t.Fatalf("projected dispatch summary = %+v want job-1 envelope", projected)
	}
}

func testTaskBrief(goal string) map[string]any {
	return map[string]any{"goal": goal, "done_when": []any{"Return grounded results."}}
}
