package blueprints_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/blueprint"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/conditionstest"
	workflowblueprints "github.com/lycaon/lycaon/internal/workflow/blueprints"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/internal/workflow/runstate/runstatetest"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestSyncBlueprintTranscriptPreservesOrdOnPatch(t *testing.T) {
	mgr, sessStore, blueprintMgr, _ := testManagerWithRegistry(t)
	ctx := t.Context()
	run, err := mgr.Starts.StartHuman(ctx, "sess-1", api.StartWorkflowRunRequest{
		WorkflowID: "plan", WorkflowVersion: "1.0.1", Request: "test request",
	})
	testutil.FailErr(t, "StartHuman", err)
	run = completePlanIntakeT(ctx, t, mgr, run)
	run, err = completePlanResearchAtDepthNone(ctx, mgr, run)
	testutil.FailErr(t, "completePlanResearchAtDepthNone", err)
	seedValidPlanContent(t, blueprintMgr, run.BlueprintPath)
	// Before the approval phase (when CanApprove is false), patching the card
	// must NOT mark it revised.
	testutil.FailErr(t, "SyncBlueprintTranscript pre-approval append", mgr.Blueprints.SyncBlueprintTranscript(ctx, run.ProjectID, run.BlueprintPath, false))
	preBody := conditionstest.PlanWithTasks + "\nDraft edit.\n"
	preCur, err := blueprintMgr.Get(ctx, run.ProjectID, run.BlueprintPath)
	testutil.FailErr(t, "Get before pre-approval patch", err)
	_, err = blueprintMgr.Store.UpdateContent(ctx, run.ProjectID, run.BlueprintPath, preBody, blueprint.ContentDigest(preCur.Content))
	testutil.FailErr(t, "Update pre-approval blueprint", err)
	testutil.FailErr(t, "SyncBlueprintTranscript pre-approval patch", mgr.Blueprints.SyncBlueprintTranscript(ctx, run.ProjectID, run.BlueprintPath, true))
	preMsgs, err := sessStore.Transcript.GetMessages(ctx, run.SessionID)
	testutil.FailErr(t, "GetMessages after pre-approval patch", err)
	prePatched, ok := findBlueprintTranscriptMessage(preMsgs, run.BlueprintPath)
	if !ok || prePatched.Blueprint == nil {
		t.Fatal("expected blueprint transcript row after pre-approval patch")
	}
	if prePatched.Blueprint.CanApprove || prePatched.Blueprint.Status == api.BlueprintTranscriptStatusRevised {
		t.Fatalf("pre-approval patch marked card revised or approvable: %+v", prePatched.Blueprint)
	}

	run, err = advancePlanThroughExpand(ctx, mgr, run)
	testutil.FailErr(t, "advancePlanThroughExpand", err)
	run, err = completePlanReviewAtDepthNone(ctx, mgr, run)
	testutil.FailErr(t, "completePlanReviewAtDepthNone", err)

	testutil.FailErr(t, "SyncBlueprintTranscript append", mgr.Blueprints.SyncBlueprintTranscript(ctx, run.ProjectID, run.BlueprintPath, false))
	msgs, err := sessStore.Transcript.GetMessages(ctx, run.SessionID)
	testutil.FailErr(t, "GetMessages after append", err)
	blueprintRow, ok := findBlueprintTranscriptMessage(msgs, run.BlueprintPath)
	if !ok {
		t.Fatal("expected blueprint transcript row")
	}
	ordBefore := blueprintRow.Ord

	body := conditionstest.PlanWithTasks + "\nRevised.\n"
	current, err := blueprintMgr.Get(ctx, run.ProjectID, run.BlueprintPath)
	testutil.FailErr(t, "Get before patch", err)
	updated, err := blueprintMgr.Store.UpdateContent(ctx, run.ProjectID, run.BlueprintPath, body, blueprint.ContentDigest(current.Content))
	testutil.FailErr(t, "Update blueprint", err)
	testutil.FailErr(t, "SyncBlueprintTranscript patch", mgr.Blueprints.SyncBlueprintTranscript(ctx, run.ProjectID, run.BlueprintPath, true))

	msgs, err = sessStore.Transcript.GetMessages(ctx, run.SessionID)
	testutil.FailErr(t, "GetMessages after patch", err)
	patched, ok := findBlueprintTranscriptMessage(msgs, run.BlueprintPath)
	if !ok {
		t.Fatal("expected blueprint transcript row after patch")
	}
	if patched.ID != blueprintRow.ID {
		t.Fatalf("blueprint row id changed: %q -> %q", blueprintRow.ID, patched.ID)
	}
	if patched.Ord != ordBefore {
		t.Fatalf("ord changed: %d -> %d", ordBefore, patched.Ord)
	}
	if patched.Content != updated.Content {
		t.Fatalf("content = %q want %q", patched.Content, updated.Content)
	}
	if patched.Blueprint == nil || patched.Blueprint.Status != api.BlueprintTranscriptStatusRevised {
		t.Fatalf("blueprint meta status = %+v", patched.Blueprint)
	}
}

func TestTriggerPhaseEnterSyncsBlueprintApprovalTranscriptForAnyPhaseName(t *testing.T) {
	mgr, _, blueprintMgr, projectDir := testManagerWithRegistry(t)
	ctx := t.Context()
	run, err := mgr.Starts.StartHuman(ctx, "sess-1", api.StartWorkflowRunRequest{
		WorkflowID: "options", WorkflowVersion: "1.0.1",
	})
	testutil.FailErr(t, "StartHuman options", err)

	content := "---\nstatus: draft\ncriterion: minimal surface\nwinner: package function\n---\nKeep the package API.\n"
	_, err = blueprintMgr.Update(ctx, run.ProjectID, run.BlueprintPath, &content, nil)
	testutil.FailErr(t, "write the selection", err)

	manifest, err := mgr.Resolver.ForRun(ctx, run)
	testutil.FailErr(t, "manifestForRun", err)
	approvalPhase, ok := manifest.PhaseByID("select")
	if !ok || approvalPhase.HumanApproval == nil {
		t.Fatal("options select must be a human approval phase")
	}
	run.CurrentPhase = approvalPhase.ID
	testutil.FailErr(t, "Store.Update select phase", runstatetest.Save(ctx, mgr.Store, run))
	vars := runstate.StampHumanApprovalPhase(nil, approvalPhase.HumanApproval, run.BlueprintPath)
	testutil.FailErr(t, "Store.UpdateVars approval phase", mgr.Store.State.UpdateVars(ctx, run, projectDir, vars))

	testutil.FailErr(t, "Entries.Trigger approval phase", mgr.Phases.Entries.Trigger(ctx, run, run.Revision, projectDir, approvalPhase))
	msgs, err := mgr.TranscriptStore.GetMessages(ctx, run.SessionID)
	testutil.FailErr(t, "GetMessages", err)
	blueprintRow, found := findBlueprintTranscriptMessage(msgs, run.BlueprintPath)
	if !found || blueprintRow.Blueprint == nil {
		t.Fatal("expected options approval transcript row")
	}
	if blueprintRow.Blueprint.Status != api.BlueprintTranscriptStatusAwaitingApproval ||
		!blueprintRow.Blueprint.CanApprove || !blueprintRow.Blueprint.ShowActions {
		t.Fatalf("approval transcript meta = %+v", blueprintRow.Blueprint)
	}
}

func findBlueprintTranscriptMessage(messages []api.Message, path string) (api.Message, bool) {
	for i := len(messages) - 1; i >= 0; i-- {
		message := messages[i]
		if api.IsBlueprintMessage(message) && message.Blueprint != nil && message.Blueprint.BlueprintPath == path {
			return message, true
		}
	}
	return api.Message{}, false
}

func countBlueprintTranscriptMessages(messages []api.Message) int {
	n := 0
	for _, message := range messages {
		if api.IsBlueprintMessage(message) {
			n++
		}
	}
	return n
}

type failOnceUpdateTranscriptStore struct {
	workflowblueprints.TranscriptStore
	remainingFailures int
	err               error
}

func (f *failOnceUpdateTranscriptStore) ChangeMessage(ctx context.Context, sessionID, messageID string, change func(*api.Message) (bool, error)) (api.Message, bool, error) {
	if f.remainingFailures > 0 {
		f.remainingFailures--
		return api.Message{}, false, f.err
	}
	return f.TranscriptStore.ChangeMessage(ctx, sessionID, messageID, change)
}

func TestRetargetTranscriptUpdateFailurePreservesMoveAndSelfHealsOnNextWrite(t *testing.T) {
	mgr, sessStore, blueprintMgr, _ := testManagerWithRegistry(t)
	ctx := t.Context()
	run, err := mgr.Starts.StartHuman(ctx, "sess-1", api.StartWorkflowRunRequest{
		WorkflowID: "plan", WorkflowVersion: "1.0.1",
	})
	testutil.FailErr(t, "StartHuman", err)
	from := run.BlueprintPath
	if !blueprint.IsProvisionalPath(from) {
		t.Fatalf("start path %q should be provisional", from)
	}

	testutil.FailErr(t, "SyncBlueprintTranscript initial", mgr.Blueprints.SyncBlueprintTranscript(ctx, run.ProjectID, from, false))
	msgs, err := sessStore.Transcript.GetMessages(ctx, run.SessionID)
	testutil.FailErr(t, "GetMessages initial", err)
	initialCard, ok := findBlueprintTranscriptMessage(msgs, from)
	if !ok {
		t.Fatal("expected initial provisional blueprint card")
	}

	mgr.Blueprints.TranscriptStore = &failOnceUpdateTranscriptStore{
		TranscriptStore:   sessStore.Transcript,
		remainingFailures: 1,
		err:               errors.New("transient transcript write failure"),
	}

	titledBody := "---\ntitle: Feature Rollout Plan\n---\n\n# Feature Rollout Plan\n\nInitial plan body.\n"
	moved, err := blueprintMgr.Update(ctx, run.ProjectID, from, &titledBody, nil)
	testutil.FailErr(t, "Update should succeed despite transcript card failure", err)
	if moved == nil || moved.Path == from || blueprint.IsProvisionalPath(moved.Path) {
		t.Fatalf("moved blueprint = %+v, want non-provisional path different from %q", moved, from)
	}

	reboundRun, err := mgr.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "Get run after Update", err)
	if reboundRun.BlueprintPath != moved.Path {
		t.Fatalf("run BlueprintPath = %q, want %q", reboundRun.BlueprintPath, moved.Path)
	}

	// Card still holds the old path because the retarget card update failed once.
	msgs, err = sessStore.Transcript.GetMessages(ctx, run.SessionID)
	testutil.FailErr(t, "GetMessages after failed card retarget", err)
	if _, stillOld := findBlueprintTranscriptMessage(msgs, from); !stillOld {
		t.Fatalf("expected card to remain at old path %q before self-heal", from)
	}

	// Next write and sync self-heals the existing card in place with no duplicate.
	revisedBody := "---\ntitle: Feature Rollout Plan\n---\n\n# Feature Rollout Plan\n\nUpdated plan body.\n"
	updated, err := blueprintMgr.Update(ctx, run.ProjectID, moved.Path, &revisedBody, nil)
	testutil.FailErr(t, "second Update at moved path", err)
	testutil.FailErr(t, "SyncBlueprintTranscript self-heal", mgr.Blueprints.SyncBlueprintTranscript(ctx, run.ProjectID, updated.Path, false))

	msgs, err = sessStore.Transcript.GetMessages(ctx, run.SessionID)
	testutil.FailErr(t, "GetMessages after self-heal", err)
	if got := countBlueprintTranscriptMessages(msgs); got != 1 {
		t.Fatalf("blueprint card count = %d, want 1", got)
	}
	healed, ok := findBlueprintTranscriptMessage(msgs, moved.Path)
	if !ok {
		t.Fatalf("expected healed card at %q", moved.Path)
	}
	if healed.ID != initialCard.ID {
		t.Fatalf("healed card ID = %q, want %q", healed.ID, initialCard.ID)
	}
	if healed.Ord != initialCard.Ord {
		t.Fatalf("healed card Ord = %d, want %d", healed.Ord, initialCard.Ord)
	}
	if healed.Content != updated.Content {
		t.Fatalf("healed card content = %q, want %q", healed.Content, updated.Content)
	}
}

func TestRunSyncSelfHealsBlueprintCardAfterFailedRetargetUpdate(t *testing.T) {
	mgr, sessStore, blueprintMgr, _ := testManagerWithRegistry(t)
	ctx := t.Context()
	run, err := mgr.Starts.StartHuman(ctx, "sess-1", api.StartWorkflowRunRequest{
		WorkflowID: "plan", WorkflowVersion: "1.0.1",
	})
	testutil.FailErr(t, "StartHuman", err)
	from := run.BlueprintPath
	if !blueprint.IsProvisionalPath(from) {
		t.Fatalf("start path %q should be provisional", from)
	}

	testutil.FailErr(t, "SyncBlueprintTranscript initial", mgr.Blueprints.SyncBlueprintTranscript(ctx, run.ProjectID, from, false))
	msgs, err := sessStore.Transcript.GetMessages(ctx, run.SessionID)
	testutil.FailErr(t, "GetMessages initial", err)
	initialCard, ok := findBlueprintTranscriptMessage(msgs, from)
	if !ok {
		t.Fatal("expected initial provisional blueprint card")
	}

	// Write content with a declared title directly to the file store so the run
	// write notification triggers maybeRetargetBoundBlueprint and SyncTranscriptForRun.
	current, err := blueprintMgr.Get(ctx, run.ProjectID, from)
	testutil.FailErr(t, "Get provisional blueprint", err)
	titledBody := "---\ntitle: Sync Self Heal Plan\n---\n\n# Sync Self Heal Plan\n\nBody.\n"
	_, err = blueprintMgr.Store.UpdateContent(ctx, run.ProjectID, from, titledBody, blueprint.ContentDigest(current.Content))
	testutil.FailErr(t, "Store.UpdateContent", err)

	mgr.Blueprints.TranscriptStore = &failOnceUpdateTranscriptStore{
		TranscriptStore:   sessStore.Transcript,
		remainingFailures: 1,
		err:               errors.New("transient transcript write failure"),
	}

	mgr.Blueprints.NotifyBlueprintPathWritten(ctx, run.SessionID, "", from)

	reboundRun, err := mgr.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "Get run after NotifyBlueprintPathWritten", err)
	if reboundRun.BlueprintPath == from || blueprint.IsProvisionalPath(reboundRun.BlueprintPath) {
		t.Fatalf("run BlueprintPath = %q, want non-provisional path different from %q", reboundRun.BlueprintPath, from)
	}

	msgs, err = sessStore.Transcript.GetMessages(ctx, run.SessionID)
	testutil.FailErr(t, "GetMessages after run sync", err)
	if got := countBlueprintTranscriptMessages(msgs); got != 1 {
		t.Fatalf("blueprint card count = %d, want 1", got)
	}
	healed, ok := findBlueprintTranscriptMessage(msgs, reboundRun.BlueprintPath)
	if !ok {
		t.Fatalf("expected run sync to self-heal card to %q", reboundRun.BlueprintPath)
	}
	if healed.ID != initialCard.ID {
		t.Fatalf("healed card ID = %q, want %q", healed.ID, initialCard.ID)
	}
	if healed.Ord != initialCard.Ord {
		t.Fatalf("healed card Ord = %d, want %d", healed.Ord, initialCard.Ord)
	}
	if healed.WorkflowRunID != run.ID {
		t.Fatalf("healed card WorkflowRunID = %q, want %q", healed.WorkflowRunID, run.ID)
	}

	// Another run's card at the same path stays as it is while this run repairs its own.
	stale := healed
	stale.Blueprint = initialCard.Blueprint
	_, err = storetest.ReplaceMessage(ctx, sessStore.Transcript, run.SessionID, healed.ID, stale)
	testutil.FailErr(t, "return the card to its old path", err)
	ended := time.Now().UTC()
	earlier := &api.WorkflowRun{
		ID: "earlier-run", SessionID: run.SessionID, ProjectID: run.ProjectID, WorkflowID: run.WorkflowID,
		WorkflowVersion: run.WorkflowVersion, Status: api.WorkflowRunStatusComplete, CurrentPhase: run.CurrentPhase,
		Revision: 1, CreatedAt: ended, UpdatedAt: ended, CompletedAt: &ended,
	}
	testutil.FailErr(t, "create the earlier run", runstatetest.Start(ctx, mgr.Store, earlier, "", nil))
	foreignMeta := *healed.Blueprint
	foreign := api.Message{
		ID: "foreign-card", Role: api.MessageRoleAssistant, Kind: api.MessageKindBlueprint, Visibility: api.MessageVisibilityTranscript,
		Content: "earlier run", WorkflowRunID: earlier.ID, Blueprint: &foreignMeta, CreatedAt: healed.CreatedAt,
	}
	testutil.FailErr(t, "add another run's card", sessStore.Transcript.AppendMessages(ctx, run.SessionID, foreign))
	testutil.FailErr(t, "sync beside another run's card", mgr.Blueprints.SyncBlueprintTranscript(ctx, run.ProjectID, reboundRun.BlueprintPath, false))
	msgs, err = sessStore.Transcript.GetMessages(ctx, run.SessionID)
	testutil.FailErr(t, "GetMessages beside another run's card", err)
	for _, msg := range msgs {
		switch msg.ID {
		case healed.ID:
			if msg.Blueprint == nil || msg.Blueprint.BlueprintPath != reboundRun.BlueprintPath {
				t.Errorf("own card = %+v, want path %q", msg.Blueprint, reboundRun.BlueprintPath)
			}
		case foreign.ID:
			if msg.Content != foreign.Content {
				t.Errorf("another run's card was rewritten to %q", msg.Content)
			}
		}
	}
}
