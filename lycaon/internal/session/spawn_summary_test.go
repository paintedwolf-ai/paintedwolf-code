package session_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/coordinator/promptloop"
	"github.com/lycaon/lycaon/internal/datamark"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/worker/workertest"
	"github.com/lycaon/lycaon/internal/workflow"
	"github.com/lycaon/lycaon/internal/workflow/persistence"
	"github.com/lycaon/lycaon/internal/zstdcodec"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestAppendWorkerSummaryAndTags(t *testing.T) {
	ctx := context.Background()
	store := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := session.NewHost(store, session.Models{Client: llm.NewMockProvider(&llm.MockConfig{}), Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	parent, err := store.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session in store", err)
	child, err := store.Sessions.CreateChild(ctx, parent, api.SpawnChildRequest{AgentType: "implementer"})
	testutil.FailErr(t, "create child", err)
	long := strings.Repeat("x", 5000)
	testdbseed.InsertWorkerJob(t, store.DB(), "job-1", child.ID)
	if _, err := mgr.Workers.Summaries.Append(ctx, parent.ID, workeroutcomes.SummaryInput{
		Status:         string(api.WorkerSummaryStatusComplete),
		Summary:        long,
		DelegationID:   "dep-1",
		LegID:          "leg-1",
		JobID:          "job-1",
		ChildSessionID: child.ID,
		AgentType:      "implementer",
	}); err != nil {
		testutil.FailErr(t, "mgr.Workers.Summaries.Append failed", err)
	}
	tags, err := mgr.Workers.Summaries.Tags(ctx, parent.ID)
	testutil.FailErr(t, "mgr.WorkerSummaryTags failed", err)
	if len(tags) != 1 || tags[0].LegID != "leg-1" {
		t.Fatalf("tags = %+v", tags)
	}
}

func TestAppendWorkerSummaryOverBudgetRetainsPolicyFeedback(t *testing.T) {
	ctx := context.Background()
	store := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := session.NewHost(store, session.Models{Client: llm.NewMockProvider(&llm.MockConfig{}), Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	mgr.SetOARPipeline(sessionTestOARPipeline(t), oar.NewRenderer(nil, nil))
	parent, err := store.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session in store", err)
	child, err := store.Sessions.CreateChild(ctx, parent, api.SpawnChildRequest{AgentType: "security-reviewer"})
	testutil.FailErr(t, "create child", err)
	opts, err := mgr.Workers.WorkerSummaryFinalizeOpts(ctx, child)
	testutil.FailErr(t, "finalize opts", err)
	max := opts.MaxChars
	if max <= 0 {
		t.Fatalf("worker summary max chars = %d", max)
	}
	long := strings.Repeat("x", max+1000)
	if len(long) <= max {
		t.Fatalf("len(long)=%d max=%d", len(long), max)
	}
	testdbseed.InsertWorkerJob(t, store.DB(), "job-over", child.ID)
	status, err := mgr.Workers.Summaries.Append(ctx, parent.ID, workeroutcomes.SummaryInput{
		Report: workercompletion.WorkerCompletionReport{Brief: long, LegStatus: "complete"},
		JobID:  "job-over", ChildSessionID: child.ID, AgentType: "security-reviewer",
	})
	testutil.FailErr(t, "AppendWorkerSummary", err)
	if status != "partial" {
		t.Fatalf("status = %q want partial from measured budget", status)
	}
	msgs, err := store.Transcript.GetMessages(ctx, parent.ID)
	testutil.FailErr(t, "GetMessages", err)
	if len(msgs) != 3 || msgs[1].Role != api.MessageRoleTool || msgs[1].WorkerSummary != nil ||
		msgs[2].Role != api.MessageRoleUser || msgs[2].Origin != api.MessageOriginHost ||
		msgs[2].WorkerSummary == nil || msgs[2].WorkerSummary.Status != "partial" {
		t.Fatalf("msgs = %+v want task call/tool dispatch + host partial worker_summary", msgs)
	}
	if !strings.Contains(msgs[2].Content, "<task") {
		t.Fatalf("content = %q want the completion envelope as the model-facing body", msgs[2].Content)
	}
	if !strings.Contains(msgs[2].WorkerSummary.Envelope, "<task") {
		t.Fatalf("envelope = %v want completion envelope", msgs[2].WorkerSummary)
	}
	for _, part := range msgs[2].ContentParts {
		if strings.Contains(part.Content, long) {
			t.Fatalf("the model is shown %d characters of a report over the limit of %d", len(part.Content), max)
		}
		if fromHost := part.Origin == api.MessageOriginHost; fromHost != strings.Contains(part.Content, policycode.WorkerSummaryTooLong.String()) || fromHost == strings.Contains(part.Content, long[:max/2]) {
			t.Fatalf("host check and worker words are not in their own parts: %s part %.400q", part.Origin, part.Content)
		}
	}
	if !strings.Contains(msgs[2].WorkerSummary.Envelope, policycode.WorkerSummaryTooLong.String()) {
		t.Fatalf("envelope = %q must retain %s from the evaluated budget", msgs[2].WorkerSummary.Envelope, policycode.WorkerSummaryTooLong)
	}
}

// The data folder is set after the host is built. A long report lies there, and
// the chat that reads its card opens it at the path the card names.
func TestALongReportIsKeptInTheDataFolderOfTheHost(t *testing.T) {
	t.Setenv("LYCAON_CONFIG_DIR", filepath.Join(t.TempDir(), "default"))
	dataDir := filepath.Join(t.TempDir(), "other")
	store := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := session.NewHost(store, session.Models{Client: llm.NewMockProvider(&llm.MockConfig{}), Limits: settings.DefaultSessionLimits()}, toolstest.NewRegistry())
	mgr.SetDataDir(dataDir)
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	mgr.SetOARPipeline(sessionTestOARPipeline(t), oar.NewRenderer(nil, nil))
	parent, err := store.Sessions.Create(t.Context(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create chat", err)
	child, err := store.Sessions.CreateChild(t.Context(), parent, api.SpawnChildRequest{AgentType: "web-researcher"})
	testutil.FailErr(t, "create worker", err)
	opts, err := mgr.Workers.WorkerSummaryFinalizeOpts(t.Context(), child)
	testutil.FailErr(t, "read the report limit", err)
	testdbseed.InsertWorkerJob(t, store.DB(), "job-1", child.ID)
	_, err = mgr.Workers.Summaries.Append(t.Context(), parent.ID, workeroutcomes.SummaryInput{
		Report: workercompletion.WorkerCompletionReport{Brief: strings.Repeat("An observation.\n", opts.MaxChars/8) + "END_MARKER", LegStatus: "complete"},
		JobID:  "job-1", ChildSessionID: child.ID, AgentType: "web-researcher",
	})
	testutil.FailErr(t, "deliver the report", err)

	messages, err := store.Transcript.GetMessages(t.Context(), parent.ID)
	testutil.FailErr(t, "read chat", err)
	var paths []string
	for _, part := range messages[len(messages)-1].ContentParts {
		if part.Origin == api.MessageOriginHost {
			paths = append(paths, tooloutput.SpillPaths(part.Content)...)
		}
	}
	if len(paths) != 1 {
		t.Fatalf("the card names %d files, want 1: %+v", len(paths), messages[len(messages)-1].ContentParts)
	}
	reader, err := mgr.ToolContext.BuildSourceContext(t.Context(), parent, "coordinator")
	testutil.FailErr(t, "build the chat's tool context", err)
	resolved, err := projectpaths.ResolveRead(t.Context(), nil, reader, "@output/"+paths[0])
	testutil.FailErr(t, "resolve the path on the card", err)
	if want := tooloutput.DiskPath(project.HostDataDir(dataDir, parent.ProjectID), paths[0]); filepath.Clean(resolved.Abs) != filepath.Clean(want) {
		t.Fatalf("the card's path leads to %s, want %s", resolved.Abs, want)
	}
	file, err := os.Open(resolved.Abs)
	testutil.FailErr(t, "open the kept report", err)
	defer func() { _ = file.Close() }()
	kept, err := zstdcodec.ReadBounded(file, 1<<22)
	testutil.FailErr(t, "read the kept report", err)
	if !strings.Contains(string(kept), "END_MARKER") {
		t.Fatal("the kept report lost its end")
	}
	if _, err := os.Stat(project.HostDataDir("", parent.ProjectID)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the default folder holds project data: %v", err)
	}
}

func TestAppendWorkerSummaryWithoutReportRaisesReportMissing(t *testing.T) {
	ctx := context.Background()
	store := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := session.NewHost(store, session.Models{Client: llm.NewMockProvider(&llm.MockConfig{}), Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	mgr.SetOARPipeline(sessionTestOARPipeline(t), oar.NewRenderer(nil, nil))
	parent, err := store.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session in store", err)
	child, err := store.Sessions.CreateChild(ctx, parent, api.SpawnChildRequest{AgentType: "implementer"})
	testutil.FailErr(t, "create child", err)
	testdbseed.InsertWorkerJob(t, store.DB(), "job-empty", child.ID)
	if _, err := mgr.Workers.Summaries.Append(ctx, parent.ID, workeroutcomes.SummaryInput{
		Status: string(api.WorkerSummaryStatusPartial),
		JobID:  "job-empty", ChildSessionID: child.ID, AgentType: "implementer",
	}); err != nil {
		testutil.FailErr(t, "mgr.AppendWorkerSummary failed", err)
	}
	msgs, err := store.Transcript.GetMessages(ctx, parent.ID)
	testutil.FailErr(t, "store.GetMessages failed", err)
	if len(msgs) != 3 || msgs[1].Role != api.MessageRoleTool || msgs[1].WorkerSummary != nil ||
		msgs[2].Role != api.MessageRoleUser || msgs[2].Origin != api.MessageOriginHost ||
		msgs[2].WorkerSummary == nil || msgs[2].WorkerSummary.Status != "partial" {
		t.Fatalf("msgs = %+v want task call/tool dispatch + host partial worker_summary", msgs)
	}
	if !strings.Contains(msgs[2].Content, "<task") {
		t.Fatalf("content = %q want the completion envelope as the model-facing body", msgs[2].Content)
	}
	toolEnvelope := msgs[2].WorkerSummary.Envelope
	if !strings.Contains(toolEnvelope, `hint_code="WORKER_COMPLETION_REPORT_MISSING"`) &&
		!strings.Contains(toolEnvelope, "WORKER_COMPLETION_REPORT_MISSING") {
		t.Fatalf("tool envelope = %q want WORKER_COMPLETION_REPORT_MISSING", toolEnvelope)
	}
}

func TestAppendWorkerSummaryRefusesAnUndeclaredStatus(t *testing.T) {
	ctx := context.Background()
	store := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := session.NewHost(store, session.Models{Client: llm.NewMockProvider(&llm.MockConfig{}), Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	parent, err := store.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session in store", err)
	child, err := store.Sessions.CreateChild(ctx, parent, api.SpawnChildRequest{AgentType: "implementer"})
	testutil.FailErr(t, "create child", err)
	for _, status := range []string{"", "unrecognized"} {
		if _, err := mgr.Workers.Summaries.Append(ctx, parent.ID, workeroutcomes.SummaryInput{
			Status: status, Summary: "The worker wrote text.",
			JobID: "job-undeclared", ChildSessionID: child.ID, AgentType: "implementer",
		}); err == nil {
			t.Fatalf("status %q was accepted", status)
		}
	}
	msgs, err := store.Transcript.GetMessages(ctx, parent.ID)
	testutil.FailErr(t, "store.GetMessages failed", err)
	if len(msgs) != 0 {
		t.Fatalf("refused summaries wrote %d messages", len(msgs))
	}
}

func TestAppendWorkerSummaryWriteWorkerOpenStatus(t *testing.T) {
	ctx := context.Background()
	database := testdbfixture.Open(t, "session-workers.db")
	testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, t.TempDir())
	store := store.NewSQL(database)
	mgr := session.NewHost(store, session.Models{Client: llm.NewMockProvider(&llm.MockConfig{}), Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	q, qReads := workertest.OnDatabase(t, database, 4)
	mgr.SetWorkerQueue(qReads, q, q.Branches)
	primary, overlay, scope := overlaySourceFixture(t, database)
	parent, err := store.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session in store", err)
	child, err := store.Sessions.CreateChild(ctx, parent, api.SpawnChildRequest{AgentType: "implementer"})
	testutil.FailErr(t, "create child", err)
	jobID, err := q.EnqueueWithProjectID(ctx, testdbseed.DefaultProjectID, api.WorkerTask{
		Prompt:          "fixture",
		Brief:           "fixture",
		ParentSessionID: parent.ID,
		ProjectID:       testdbseed.DefaultProjectID,
		WorkspacePath:   primary,
		ChildSessionID:  child.ID,
		AgentType:       "implementer",
		Status:          api.WorkerStatusComplete,
		MergeStatus:     api.WorkerMergeStatusPending,
		WorkerFolders:   api.WorkerFolders{WorkspaceRoot: overlay},
		Scope:           &scope,
	})
	testutil.FailErr(t, "EnqueueWithProjectID", err)
	bindWorkerFixture(t, database, jobID, overlay, primary, api.WorkerMergeStatusPending)
	// The worker folder contains a change, but this historical round has no
	// stored inspection. A later folder cannot prove what the worker delivered.
	var grounding api.CitationGrounding
	status, err := mgr.Workers.Summaries.Append(ctx, parent.ID, workeroutcomes.SummaryInput{
		GroundingOut:   &grounding,
		JobID:          jobID,
		ChildSessionID: child.ID,
		AgentType:      "implementer",
		Summary:        "Created game.py",
		Report:         workercompletion.WorkerCompletionReport{Brief: "Created game.py", LegStatus: "complete"},
		Status:         "complete",
	})
	testutil.FailErr(t, "AppendWorkerSummary", err)
	var artifact api.CitationGroundingCheckStatus
	for _, check := range grounding.Checks {
		if check.ID == "implementer_artifact" {
			artifact = check.Status
		}
	}
	if artifact != api.CitationGroundingCheckStatusAdvisory {
		t.Fatalf("historical worker artifact = %q, want unknown", artifact)
	}
	if status != "open" {
		t.Fatalf("status = %q want open", status)
	}
	msgs, err := store.Transcript.GetMessages(ctx, parent.ID)
	testutil.FailErr(t, "GetMessages", err)
	var summary *api.WorkerSummaryMeta
	for _, msg := range msgs {
		if msg.WorkerSummary != nil {
			summary = msg.WorkerSummary
			break
		}
	}
	if summary == nil {
		t.Fatalf("msgs = %+v want worker_summary", msgs)
	}
	if summary.Status != api.WorkerSummaryStatusOpen {
		t.Fatalf("worker_summary.status = %q", summary.Status)
	}
}

func TestAppendWorkerSummaryUnmetEvidenceKeepsDeliveredWork(t *testing.T) {
	ctx := context.Background()
	database := testdbfixture.Open(t, "session-workers.db")
	testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, t.TempDir())
	sessionStore := store.NewSQL(database)
	mgr := session.NewHost(sessionStore, session.Models{Client: llm.NewMockProvider(&llm.MockConfig{}), Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	q, qReads := workertest.OnDatabase(t, database, 4)
	mgr.SetWorkerQueue(qReads, q, q.Branches)
	primary, overlay, scope := overlaySourceFixture(t, sessionStore.DB())
	parent, err := sessionStore.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session in store", err)
	child, err := sessionStore.Sessions.CreateChild(ctx, parent, api.SpawnChildRequest{AgentType: "implementer"})
	testutil.FailErr(t, "create child", err)
	jobID, err := q.EnqueueWithProjectID(ctx, testdbseed.DefaultProjectID, api.WorkerTask{
		Prompt:          "fixture",
		Brief:           "fixture",
		ParentSessionID: parent.ID,
		ProjectID:       testdbseed.DefaultProjectID,
		WorkspacePath:   primary,
		WorkerFolders:   api.WorkerFolders{WorkspaceRoot: overlay},
		ChildSessionID:  child.ID,
		AgentType:       "implementer",
		Status:          api.WorkerStatusComplete,
		MergeStatus:     api.WorkerMergeStatusPending,
		Scope:           &scope,
	})
	testutil.FailErr(t, "EnqueueWithProjectID", err)
	bindWorkerFixture(t, sessionStore.DB(), jobID, overlay, primary, api.WorkerMergeStatusPending)
	status, err := mgr.Workers.Summaries.Append(ctx, parent.ID, workeroutcomes.SummaryInput{
		JobID:          jobID,
		ChildSessionID: child.ID,
		AgentType:      "implementer",
		Summary:        "Created game.py",
		Report:         workercompletion.WorkerCompletionReport{Brief: "Created game.py", LegStatus: "complete"},
		Status:         "complete",
	})
	testutil.FailErr(t, "AppendWorkerSummary", err)
	if status != "open" {
		t.Fatalf("status = %q want open", status)
	}
	msgs, err := sessionStore.Transcript.GetMessages(ctx, parent.ID)
	testutil.FailErr(t, "GetMessages", err)
	var summary *api.WorkerSummaryMeta
	for _, msg := range msgs {
		if msg.WorkerSummary != nil {
			summary = msg.WorkerSummary
			break
		}
	}
	if summary == nil {
		t.Fatal("want worker_summary")
	}
	if summary.Status != api.WorkerSummaryStatusOpen {
		t.Fatalf("worker_summary.status = %q want open", summary.Status)
	}
}

func TestAppendWorkerSummaryEligibleOverlayOpens(t *testing.T) {
	ctx := context.Background()
	database := testdbfixture.Open(t, "session-workers.db")
	testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, t.TempDir())
	sessionStore := store.NewSQL(database)
	mgr := session.NewHost(sessionStore, session.Models{Client: llm.NewMockProvider(&llm.MockConfig{}), Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	ledger := sourceledger.New(testdbfixture.Open(t, "source.db"), t.TempDir(), sourceledger.Timing{})
	t.Cleanup(func() { testutil.FailErr(t, "close source snapshot store", ledger.Snapshots.Close()) })
	mgr.SetSourceLedger(ledger, ledger, tools.SourceHistory{Files: ledger.History, Comparison: ledger.Comparisons, Git: ledger.Git, Authorship: ledger.Walk}, ledger.Commands, ledger.Git, ledger.Checkpoints, ledger.Inventory)
	q, qReads := workertest.OnDatabase(t, database, 4)
	mgr.SetWorkerQueue(qReads, q, q.Branches)
	primary, overlay, scope := overlaySourceFixture(t, sessionStore.DB())
	parent, err := sessionStore.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session in store", err)
	child, err := sessionStore.Sessions.CreateChild(ctx, parent, api.SpawnChildRequest{AgentType: "implementer"})
	testutil.FailErr(t, "CreateChild", err)
	jobID, err := q.EnqueueWithProjectID(ctx, testdbseed.DefaultProjectID, api.WorkerTask{
		Prompt:          "fixture",
		Brief:           "fixture",
		ParentSessionID: parent.ID,
		ProjectID:       testdbseed.DefaultProjectID,
		WorkspacePath:   primary,
		WorkerFolders:   api.WorkerFolders{WorkspaceRoot: overlay},
		ChildSessionID:  child.ID,
		AgentType:       "implementer",
		Status:          api.WorkerStatusComplete,
		MergeStatus:     api.WorkerMergeStatusPending,
		Scope:           &scope,
	})
	testutil.FailErr(t, "EnqueueWithProjectID", err)
	bindWorkerFixture(t, sessionStore.DB(), jobID, overlay, primary, api.WorkerMergeStatusPending)
	revision, digest := sourceledger.VerificationState(ctx, ledger.Inventory, overlay)
	testutil.FailErr(t, "AppendMessages", sessionStore.Transcript.AppendMessages(ctx, child.ID, api.Message{
		Role: api.MessageRoleTool, WorkerID: jobID,
		ToolResult: &api.ToolResult{
			Content: `{"outcome":"passed"}`,
			Invocation: &api.InvocationReceipt{
				ID: "receipt-verify", Tool: "verify", Status: api.InvocationStatusCompleted,
				Evidence:       api.InvocationEvidence{Kind: "result", Ref: "message-1"},
				SourceRevision: revision, SourceRootDigest: digest,
				SourceVerdict: api.SourceVerdictPassed,
			},
		},
	}))
	status, err := mgr.Workers.Summaries.Append(ctx, parent.ID, workeroutcomes.SummaryInput{
		JobID:          jobID,
		ChildSessionID: child.ID,
		AgentType:      "implementer",
		Summary:        "Created game.py",
		Report:         workercompletion.WorkerCompletionReport{Brief: "Created game.py", LegStatus: "complete"},
		Status:         "complete",
	})
	testutil.FailErr(t, "AppendWorkerSummary", err)
	if status != "open" {
		t.Fatalf("status = %q want open", status)
	}
}

func TestAppendWorkerSummaryRejectsInvalidState(t *testing.T) {
	ctx := context.Background()
	sessionStore := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := session.NewHost(sessionStore, session.Models{Client: llm.NewMockProvider(&llm.MockConfig{}), Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	parent, err := sessionStore.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create parent", err)

	_, err = mgr.Workers.Summaries.Append(ctx, parent.ID, workeroutcomes.SummaryInput{
		JobID: "job-invalid", ChildSessionID: "child-invalid", AgentType: "implementer", Status: "completed",
	})
	if err == nil {
		t.Fatal("invalid worker state accepted")
	}
}

func TestAppendWorkerSummaryParentEnvelopeOmitsHostLedger(t *testing.T) {
	ctx := context.Background()
	sessionStore := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := session.NewHost(sessionStore, session.Models{Client: llm.NewMockProvider(&llm.MockConfig{}), Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	parent, err := sessionStore.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create parent", err)
	child, err := sessionStore.Sessions.CreateChild(ctx, parent, api.SpawnChildRequest{AgentType: "security-reviewer"})
	testutil.FailErr(t, "create child", err)
	testutil.FailErr(t, "seed child receipt", sessionStore.Transcript.AppendMessages(ctx, child.ID, api.Message{
		Role: api.MessageRoleTool,
		ToolResult: &api.ToolResult{
			Outcome: api.ToolResultOutcomeCompleted,
			Invocation: &api.InvocationReceipt{
				ID:     "6bef141c-dd8d-480c-b428-edb5338297fd",
				Tool:   "grep",
				Status: api.InvocationStatusCompleted,
				Evidence: api.InvocationEvidence{
					Kind: "result", Ref: "fb4779ad-d68e-42af-94ca-71702963f597",
				},
				SourceRevision:   "223bb346-4a7d-4325-8023-7855fffc2f54:240",
				SourceRootDigest: "f7945ae9afbd0dfcd5469ff89715fb0e",
			},
		},
	}))
	testdbseed.InsertWorkerJob(t, sessionStore.DB(), "job-survey", child.ID)
	_, err = mgr.Workers.Summaries.Append(ctx, parent.ID, workeroutcomes.SummaryInput{
		JobID:          "job-survey",
		ChildSessionID: child.ID,
		AgentType:      "security-reviewer",
		Summary:        "Surveyed authentication.",
		Report: workercompletion.WorkerCompletionReport{
			LegStatus: "complete",
			Brief:     "Surveyed authentication.",
		},
		Status: "complete",
	})
	testutil.FailErr(t, "AppendWorkerSummary", err)
	msgs, err := sessionStore.Transcript.GetMessages(ctx, parent.ID)
	testutil.FailErr(t, "GetMessages", err)
	var envelope string
	for _, m := range msgs {
		if m.WorkerSummary != nil {
			envelope = m.WorkerSummary.Envelope
			if envelope == "" {
				envelope = m.Content
			}
			break
		}
	}
	if envelope == "" {
		t.Fatal("missing parent worker envelope")
	}
	for _, banned := range []string{
		"invocation_receipts", "6bef141c", "source_revision", "source_root_digest",
		"<digest>", "<task_result>",
	} {
		if strings.Contains(envelope, banned) {
			t.Fatalf("parent envelope leaked %q: %s", banned, envelope)
		}
	}
	if !strings.Contains(envelope, "<report_json>") || !strings.Contains(envelope, "Surveyed authentication.") {
		t.Fatalf("expected summary + report_json: %s", envelope)
	}
}

func claimLoopWorker(t *testing.T, q worker.WorkerQueue, task api.WorkerTask) string {
	t.Helper()
	jobID, err := q.Enqueue(t.Context(), task)
	testutil.FailErr(t, "enqueue loop worker", err)
	claimed, err := q.ClaimNext(t.Context(), worker.ClaimRequest{ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "claim loop worker", err)
	if claimed == nil || claimed.ID != jobID {
		t.Fatalf("expected to claim worker job %s, got %v", jobID, claimed)
	}
	return jobID
}

type currentWorkerSettings struct {
	reads       []string
	budgetReads int
}

func (s *currentWorkerSettings) VerifyTestCommand(dir string) string {
	s.reads = append(s.reads, dir)
	return "go test ./..."
}

func (s *currentWorkerSettings) GetForProjectRoots([]string) (llm.ModelPolicy, error) {
	s.budgetReads++
	return llm.ModelPolicy{}, errors.New("receiver policy is unavailable")
}

func TestRecoverWorkerWithoutSettledObservation(t *testing.T) {
	code := policycode.WorkerSummaryTooLong.String()
	for _, tc := range []struct {
		name    string
		result  api.WorkerResult
		checked bool
	}{
		{"unevaluated", api.WorkerResult{Status: "complete"}, true},
		{"evaluated", api.WorkerResult{Status: "complete", ReportEvaluated: true}, false},
		{"feedback", api.WorkerResult{Status: "partial", HintCode: code, PolicyFeedback: &api.WorkerPolicyFeedback{Code: code, Effect: "block", Copy: map[string]string{"message": "Summary exceeds the limit"}}}, false},
		{"failed", api.WorkerResult{Status: "failed"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) { recoverStoredWorkerSummary(t, tc.result, tc.checked) })
	}
}

func recoverStoredWorkerSummary(t *testing.T, result api.WorkerResult, checked bool) {
	ctx := t.Context()
	db := testdbfixture.Open(t, "recovered-worker.db")
	dir := t.TempDir()
	testdbseed.InsertProjectRoot(t, db, testdbseed.DefaultProjectID, dir)
	sessions := store.NewSQL(db).Sessions
	parent, err := sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create parent", err)
	child, err := sessions.CreateChild(ctx, parent, api.SpawnChildRequest{AgentType: "implementer", Prompt: "write a file"})
	testutil.FailErr(t, "create child", err)
	queue, tasks := workertest.OnDatabase(t, db, 4)
	id := claimLoopWorker(t, queue, api.WorkerTask{
		ParentSessionID: parent.ID, ChildSessionID: child.ID, ProjectID: testdbseed.DefaultProjectID,
		WorkspacePath: dir, AgentType: "implementer", Prompt: "write a file", Brief: "write a file",
	})
	claimed, ok := tasks.Get(id)
	if !ok {
		t.Fatal("missing claim")
	}
	result.Summary = "Wrote the file."
	won, err := queue.Complete(ctx, claimed, result)
	testutil.FailErr(t, "commit outcome", err)
	if !won {
		t.Fatal("lost claim")
	}

	// Rebuild the delivery services with only the persisted result.
	q, reads := workertest.OnDatabase(t, db, 4)
	pending, err := reads.ListPendingOutcomes(ctx)
	testutil.FailErr(t, "read pending outcomes", err)
	if len(pending) != 1 || pending[0].ID != id || pending[0].Result == nil || pending[0].Result.ChangeReport != nil {
		t.Fatalf("want one result without an observation, got %+v", pending)
	}
	st := store.NewSQL(db)
	mgr := session.NewHost(st, session.Models{Client: llm.NewMockProvider(&llm.MockConfig{}), Limits: settings.DefaultSessionLimits()}, toolstest.NewRegistry())
	wf := workflow.NewManager(persistence.New(db), st, nil, nil)
	mgr.Workers.Results.SetProofs(wf.Fanout)
	mgr.Workers.Results.SetWorkflowSource(wf.Policy)
	mgr.SetWorkerQueue(reads, q, q.Branches)
	current := &currentWorkerSettings{}
	mgr.Verification.SetVerifyConfig(current)
	mgr.Limits.SetModelSources(current, nil)
	bridge := worker.SessionOutcomeBridge{Results: mgr.Workers.Results}
	testutil.FailErr(t, "deliver stored outcome", bridge.OnWorkerComplete(ctx, id, *pending[0].Result))
	messages, err := st.Transcript.GetMessages(ctx, parent.ID)
	testutil.FailErr(t, "read parent transcript", err)
	var summaries int
	for _, msg := range messages {
		summary := msg.WorkerSummary
		if summary == nil || summary.WorkerID != id {
			continue
		}
		summaries++
		if summary.Status != api.WorkerSummaryStatus(result.Status) {
			t.Fatalf("recovered summary status = %q, want %q", summary.Status, result.Status)
		}
		if result.PolicyFeedback != nil {
			wantWhat := result.PolicyFeedback.Copy["message"]
			if !strings.Contains(msg.Content, wantWhat) && !strings.Contains(summary.Envelope, wantWhat) {
				t.Fatalf("recovered feedback text missing %q: content=%q envelope=%q", wantWhat, msg.Content, summary.Envelope)
			}
			if !strings.Contains(msg.Content, result.PolicyFeedback.Code) && !strings.Contains(summary.Envelope, result.PolicyFeedback.Code) {
				t.Fatalf("recovered feedback missing code %q: content=%q envelope=%q", result.PolicyFeedback.Code, msg.Content, summary.Envelope)
			}
		} else if result.Status == "complete" {
			if !strings.Contains(msg.Content, result.Summary) && !strings.Contains(summary.Envelope, result.Summary) {
				t.Fatalf("recovered summary missing saved text %q: content=%q envelope=%q", result.Summary, msg.Content, summary.Envelope)
			}
		}
		if !checked {
			continue
		}
		if summary.Grounding == nil {
			t.Fatal("missing worker audit")
		}
		var status api.CitationGroundingCheckStatus
		for _, check := range summary.Grounding.Checks {
			if check.ID == "implementer_artifact" {
				status = check.Status
			}
		}
		if status != api.CitationGroundingCheckStatusAdvisory {
			t.Fatalf("artifact audit = %q, want unknown", status)
		}
	}
	if summaries != 1 {
		t.Fatalf("got %d summaries for the recovered job", summaries)
	}
	testutil.FailErr(t, "acknowledge delivery", q.MarkOutcomeDelivered(ctx, id))
	pending, err = reads.ListPendingOutcomes(ctx)
	testutil.FailErr(t, "check acknowledgement", err)
	if len(pending) != 0 {
		t.Fatalf("still pending: %+v", pending)
	}
	if current.budgetReads != 1 {
		t.Fatalf("one delivery read the receiver policy %d times", current.budgetReads)
	}
	if len(current.reads) != 0 {
		t.Fatalf("read current settings for a historical gap: %v", current.reads)
	}
}

// windowedClient refuses every request that is larger than its window.
type windowedClient struct {
	modelcall.LLMClient
	window   int
	unnamed  bool
	refused  int
	accepted [][]api.Message
}

func (c *windowedClient) admit(req modelcall.CompletionRequest) error {
	if used := modelcall.EstimateRequestInput(req); used > c.window {
		c.refused++
		if c.unnamed {
			return &failure.ProviderContextTooSmallError{}
		}
		return &failure.ProviderContextTooSmallError{PromptTokens: used, MaxContext: c.window}
	}
	c.accepted = append(c.accepted, slices.Clone(req.Messages))
	return nil
}

func (c *windowedClient) Complete(ctx context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
	if err := c.admit(req); err != nil {
		return nil, err
	}
	return c.LLMClient.Complete(ctx, req)
}

func (c *windowedClient) Stream(ctx context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	if err := c.admit(req); err != nil {
		return nil, err
	}
	return c.LLMClient.Stream(ctx, req)
}

// A report that no file holds and that is larger than the model goes out
// shortened, the same way in each request, and its card keeps all of it.
func TestAReportLargerThanTheModelDoesNotStopTheChat(t *testing.T) {
	for _, tc := range []struct {
		name         string
		known        int
		unnamed      bool
		wantRefusals int
	}{
		{name: "the host knows the window", known: 60_000},
		{name: "the provider names a smaller window", known: 400_000, wantRefusals: 1},
		{name: "the provider names no window", known: 400_000, unnamed: true, wantRefusals: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &windowedClient{window: 60_000, unnamed: tc.unnamed, LLMClient: llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{{Pattern: ".", Text: "Noted."}}})}
			store := storetest.New(t, testdbseed.DefaultProjectID)
			registry := toolstest.NewRegistry()
			testutil.FailErr(t, "register command", registry.Register(toolreach.ProgramTool, func(context.Context, map[string]any, tools.ToolContext) (string, error) { return "", nil }))
			mgr := session.NewHost(store, session.Models{Client: client, Limits: settings.DefaultSessionLimits()}, registry)
			wirePromptTestManager(t, mgr)
			mgr.SetPromptEngine(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: configlayout.FindModuleRoot()}))
			mgr.SetOARPipeline(sessionTestOARPipeline(t), oar.NewRenderer(nil, nil))
			cfg := compaction.DefaultCompactionConfig()
			cfg.WindowSource, cfg.ModelContextWindow = compaction.WindowSourceExplicit, tc.known
			cfg.MaxLiveBudgetTokens = tc.known
			mgr.Runner.History.SetCompactor(compaction.NewSimpleCompactor(cfg, nil))
			blocked := filepath.Join(t.TempDir(), "a-file")
			testutil.FailErr(t, "block the folder for kept reports", os.WriteFile(blocked, nil, 0o600))
			parent, err := store.Sessions.Create(t.Context(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
			testutil.FailErr(t, "create chat", err)
			_, err = mgr.Submissions.Prompt(t.Context(), parent.ID, "Survey the sources")
			testutil.FailErr(t, "open the chat", err)
			child, err := store.Sessions.CreateChild(t.Context(), parent, api.SpawnChildRequest{AgentType: "web-researcher"})
			testutil.FailErr(t, "create worker", err)
			testdbseed.InsertWorkerJob(t, store.DB(), "job-1", child.ID)
			mgr.SetDataDir(blocked)
			_, err = mgr.Workers.Summaries.Append(t.Context(), parent.ID, workeroutcomes.SummaryInput{
				Report: workercompletion.WorkerCompletionReport{Brief: strings.Repeat("An observation of the survey.\n", 12_000) + "END_MARKER", LegStatus: "complete"},
				JobID:  "job-1", ChildSessionID: child.ID, AgentType: "web-researcher",
			})
			testutil.FailErr(t, "deliver the report", err)

			readers := &recordrelations.Readers{}
			recall.NewService(store.DB().(db.ReadHandle), t.TempDir()).BindRelations(readers, recall.RelationCaller{Topology: recordrelations.Topology{SessionID: parent.ID}})
			isReport := func(msg api.Message) bool { return msg.WorkerSummary != nil }
			var shown []string
			for range 2 {
				sess, err := store.Sessions.Get(t.Context(), parent.ID)
				testutil.FailErr(t, "read chat", err)
				history, err := store.Transcript.GetMessages(t.Context(), parent.ID)
				testutil.FailErr(t, "read messages", err)
				stored := slices.IndexFunc(history, isReport)
				if stored < 0 || !strings.Contains(history[stored].ContentParts[len(history[stored].ContentParts)-1].Content, "END_MARKER") {
					t.Fatal("the stored card lost part of the report")
				}
				before := len(client.accepted)
				deps := mgr.Coordinator.RuntimeDependencies().LoopDeps()
				deps.Tools.ProgramReach = func(context.Context, string, string) *toolreach.ProgramTable {
					return promptstest.DatabasePrograms(recordrelations.Reach{}, map[string]bool{"sqlite3": true}, map[string]map[string]bool{"sqlite3": {"query": true}})
				}
				_, err = promptloop.NewPromptLoop(deps).Run(t.Context(), promptloop.PromptRunInput{
					SessionID: parent.ID, Session: sess, History: history, ProfileID: "coordinator", HostTurn: true,
				})
				testutil.FailErr(t, "run the turn on the report", err)
				if len(client.accepted) == before {
					t.Fatal("no request reached the model")
				}
				for _, request := range client.accepted[before:] {
					at := slices.IndexFunc(request, isReport)
					if at < 0 {
						t.Fatal("the request lost the report")
					}
					shown = append(shown, request[at].Content)
					if !slices.ContainsFunc(request[at].ContentParts, func(part api.MessageContentPart) bool {
						return part.Source == api.ContentSourceWorkerReportShortened && strings.Contains(part.Content, request[at].ID)
					}) {
						t.Error("the host's note does not name the record that holds the whole report")
					}
					words := request[at].ContentParts[len(request[at].ContentParts)-1].Content
					start, _ := datamark.Unwrap(words)
					start = strings.TrimRight(start, "\n")
					rows, _, err := readers.Messages(t.Context(), recordrelations.Request{Equal: map[string]any{"message_id": request[at].ID}})
					testutil.FailErr(t, "read the report back", err)
					if len(rows) != 1 {
						t.Fatalf("the chat's records hold the report %d times", len(rows))
					}
					if rest, ok := strings.CutPrefix(rows[0].Body, start); !ok || start == "" || !strings.Contains(rest, "END_MARKER") {
						t.Errorf("the chat's records hold %d bytes of the report, which do not continue the %d the request shows", len(rows[0].Body), len(start))
					}
				}
			}
			if client.refused != tc.wantRefusals {
				t.Errorf("%d requests were refused, want %d", client.refused, tc.wantRefusals)
			}
			if !strings.Contains(shown[0], "An observation of the survey.") || strings.Contains(shown[0], "END_MARKER") {
				t.Errorf("the request does not show the start of the report alone: %.3000q", shown[0])
			}
			if len(slices.Compact(shown)) != 1 {
				t.Error("later requests show the report differently")
			}
		})
	}
}
