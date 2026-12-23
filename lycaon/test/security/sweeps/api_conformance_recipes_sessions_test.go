package sweeps

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/blueprint"
	"github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/secretmatch"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testutil/conditionstest"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/worker/workertest"
	"github.com/lycaon/lycaon/internal/workeridentity"
	"github.com/lycaon/lycaon/internal/workerrecords"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowinputs "github.com/lycaon/lycaon/internal/workflow/inputs"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/internal/workspace"
	wire "github.com/lycaon/lycaon/pkg/api"
	openapi "github.com/lycaon/lycaon/test/openapi"
	"github.com/lycaon/lycaon/test/wiring"
)

// sessionRecipes cover sessions, workflow runs, checkpoints, workers,
// delegations, transcripts, programs, background processes, artifacts and
// contribution commands.
var sessionRecipes = map[string]successRecipe{
	"startWorkflowRun":        {prepare: sessionPrepareStartRun},
	"getWorkflowRun":          {prepare: sessionPrepareGetRun},
	"getWorkflowRunReport":    {prepare: sessionPrepareRunReport},
	"listSessionWorkflowRuns": {seed: sessionSeedWorkflowRuns},
	"pauseWorkflowRun":        {prepare: sessionControlRecipe("")},
	"resumeWorkflowRun":       {prepare: sessionControlRecipe("pauseWorkflowRun")},
	"cancelWorkflowRun":       {prepare: sessionControlRecipe("")},
	"exitWorkflowRun":         {prepare: sessionControlRecipe("")},
	"advanceWorkflowRun":      {prepare: sessionControlRecipe("")},
	"fireWorkflowTransition":  {prepare: sessionPrepareTransition},
	"resolveWorkflowDecision": {prepare: sessionPrepareDecision},
	"resolveWorkflowFeedback": {prepare: sessionPrepareFeedback},
	"resolveWorkflowSecret":   {prepare: sessionPrepareWorkflowSecret},

	"composeWorkflow":             {prepare: sessionPrepareCompose},
	"composeWorkflowFromTemplate": {prepare: sessionPrepareComposeFromTemplate},
	"persistWorkflow":             {prepare: sessionPreparePersist},
	"approveBlueprint":            {prepare: sessionPrepareApproveBlueprint},

	"resolveCheckpoint":              {prepare: sessionPrepareResolveCheckpoint},
	"beginCheckpointUnlockChallenge": {prepare: sessionPrepareUnlockChallenge},

	"listWorkers":            {seed: sessionSeedWorkers},
	"cancelWorker":           {prepare: sessionPrepareCancelWorker},
	"stopWorker":             {prepare: sessionPrepareStopWorker},
	"getWorkerChanges":       {prepare: sessionPrepareWorkerChanges},
	"getWorkerHistory":       {prepare: sessionPrepareWorkerHistory},
	"getWorkerJobWorkspace":  {prepare: sessionPrepareWorkerJobWorkspace},
	"restoreWorkerWorkspace": {prepare: sessionPrepareRestoreWorkspace},
	// Other deletes address the fixture chat, so it goes last.
	"deleteSession":         {stage: stageDelete, order: 1},
	"dispatchDelegationLeg": {prepare: sessionPrepareDispatchLeg},

	"previewSessionRewind":     {prepare: sessionPreparePreviewRewind},
	"rewindSession":            {prepare: sessionPrepareRewind},
	"resolveMessageNavigation": {prepare: sessionPrepareNavigation},
	"listDraftVersions":        {prepare: sessionPrepareDraftVersions},
	"updateSessionQueue":       {prepare: sessionPrepareQueueUpdate},
	"getCostSummary":           {prepare: sessionPrepareCostSummary},

	"getCommandProgramReceipt":     {prepare: sessionPrepareProgramReceipt},
	"getCommandReceiptDocument":    {prepare: sessionPrepareReceiptDocument},
	"searchCommandReceiptDocument": {prepare: sessionPrepareReceiptSearch},
	"listSessionInvocations":       {prepare: sessionPrepareInvocations},

	"getSessionBackgroundProcessOutput": {prepare: sessionPrepareProcessOutput},
	"stopBackgroundProcess":             {prepare: sessionPrepareStopProcess},
	"stopProjectBackgroundProcess":      {prepare: sessionPrepareStopProjectProcess},

	"createSessionArtifact": {prepare: sessionPrepareRecording},
	"getSessionArtifact":    {prepare: sessionPrepareGetArtifact},
	"deleteProjectArtifact": {prepare: sessionPrepareDeleteArtifact},
	"listProjectArtifacts":  {seed: sessionSeedProjectArtifacts},

	"invokeSessionCommand":       {prepare: sessionPrepareInvokeSessionCommand},
	"invokeProjectCommand":       {prepare: sessionPrepareInvokeProjectCommand},
	"resolveContributionChoices": {prepare: sessionPrepareResolveChoices},
	"landGitWorktree":            {prepare: sessionPrepareLandWorktree},
}

const sessionJSONType = "application/json"

// Fixture workflows registered on the host for run-control recipes.
const (
	sessionAdvanceWorkflow  = "conformance-advance"
	sessionFeedbackWorkflow = "conformance-feedback"
	sessionDecisionWorkflow = "conformance-decision"
	sessionReportWorkflow   = "conformance-report"
	sessionChoiceWorkflow   = "choice-transitions-fixture"
)

// sessionOnce makes a recipe's resource once per sweep, so a read recipe
// that runs in every read pass does not make another.
func sessionOnce[T any](s *conformanceSweep, key string, build func() (T, error)) (T, error) {
	if cached, ok := s.memo.load("session:" + key); ok {
		return cached.(T), nil
	}
	value, err := build()
	if err != nil {
		return value, err
	}
	s.memo.store("session:"+key, value)
	return value, nil
}

func sessionBody(v any) []byte {
	raw, err := json.Marshal(v)
	if err != nil {
		panic(fmt.Sprintf("encode recipe body: %v", err))
	}
	return raw
}

func sessionJSON(params map[string]string, body any) successInputs {
	return successInputs{params: params, body: sessionBody(body), contentType: sessionJSONType}
}

func sessionString(answer map[string]any, key string) string {
	value, _ := answer[key].(string)
	return value
}

func sessionInt(answer map[string]any, key string) int64 {
	value, _ := answer[key].(float64)
	return int64(value)
}

func sessionSettle(ctx context.Context, s *conformanceSweep) error {
	return s.host.Server.WaitForBackground(ctx)
}

func sessionSuffix() string {
	return strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
}

// sessionNewChat creates a chat in projectID and waits for its preparation.
func sessionNewChat(ctx context.Context, s *conformanceSweep, projectID, posture string) (string, error) {
	answer, err := s.prerequisite(ctx, "createSession", sessionJSON(nil, map[string]any{"project_id": projectID, "posture": posture}))
	if err != nil {
		return "", err
	}
	id := sessionString(answer, "id")
	if id == "" {
		return "", errors.New("createSession answered no id")
	}
	if err := sessionSettle(ctx, s); err != nil {
		return "", err
	}
	return id, nil
}

// sessionWorkflowChat is the chat whose runs the run-control recipes replace.
func sessionWorkflowChat(ctx context.Context, s *conformanceSweep) (string, error) {
	return sessionOnce(s, "workflow-chat", func() (string, error) {
		return sessionNewChat(ctx, s, s.fixture.project.ID, string(wire.SessionPostureBuild))
	})
}

// sessionRegisterManifests adds the fixture workflows to the host catalog.
func sessionRegisterManifests(s *conformanceSweep) error {
	_, err := sessionOnce(s, "manifests", func() (bool, error) {
		twoPhases := []workflowdef.PhaseDef{{ID: "draft", Next: "done"}, {ID: "done"}}
		s.host.RegisterManifest(workflowdef.Manifest{ID: sessionAdvanceWorkflow, Version: "1.0.0", PhaseDefs: twoPhases})
		s.host.RegisterManifest(workflowdef.Manifest{
			ID: sessionReportWorkflow, Version: "1.0.0", PhaseDefs: twoPhases,
			Controls: workflowdef.ManifestControls{Report: &workflowdef.ReportControls{Enabled: true}},
		})
		s.host.RegisterManifest(workflowdef.Manifest{
			ID: sessionFeedbackWorkflow, Version: "1.0.0",
			PhaseDefs: []workflowdef.PhaseDef{{
				ID: "clarify", CompleteWhen: "user_feedback_received:clarify",
				AdvanceWhenGateMet: wire.AdvanceWhenGateMetAuto, Next: "done",
				OnEnter: workflowdef.PhaseOnEnter{RequestUserFeedback: &workflowdef.UserFeedbackPrompt{Prompt: "REST or GraphQL?"}},
			}, {ID: "done"}},
		})
		s.host.RegisterManifest(workflowdef.Manifest{
			ID: sessionDecisionWorkflow, Version: "1.0.0",
			PhaseDefs: []workflowdef.PhaseDef{{
				ID: "confirm", CompleteWhen: "user_decision:confirm,yes",
				AdvanceWhenGateMet: wire.AdvanceWhenGateMetAuto,
				OnEnter: workflowdef.PhaseOnEnter{RequestUserFeedback: &workflowdef.UserFeedbackPrompt{
					Prompt: "Proceed?", ResponseType: wire.FeedbackResponseSingleChoice, Options: []string{"yes", "no"},
				}},
			}},
		})
		raw, err := os.ReadFile(sessionRepoFile("lycaon", "config", "fixtures", "workflows", "choice-transitions.yaml"))
		if err != nil {
			return false, err
		}
		choice, err := workflowdef.ParseManifestYAML(raw)
		if err != nil {
			return false, err
		}
		s.host.RegisterManifest(choice)
		return true, nil
	})
	return err
}

// sessionRun is a started workflow run at its settled revision.
type sessionRun struct {
	id, session string
	revision    int64
}

func sessionRunRevision(ctx context.Context, s *conformanceSweep, runID string) (int64, error) {
	answer, err := s.prerequisite(ctx, "getWorkflowRun", successInputs{params: map[string]string{"id": runID}})
	if err != nil {
		return 0, err
	}
	return sessionInt(answer, "revision"), nil
}

// sessionStartBody is a start request that replaces the chat's active run.
func sessionStartBody(ctx context.Context, s *conformanceSweep, chat string, fields map[string]any) (map[string]any, error) {
	body := map[string]any{"operation_id": uuid.NewString()}
	for name, value := range fields {
		body[name] = value
	}
	answer, err := s.prerequisite(ctx, "getActiveWorkflowRun", successInputs{params: map[string]string{"id": chat}})
	if err != nil {
		return nil, err
	}
	if active, ok := answer["run"].(map[string]any); ok {
		body["replace_run_id"] = sessionString(active, "id")
		body["expected_revision"] = sessionInt(active, "revision")
	}
	return body, nil
}

func sessionStartRun(ctx context.Context, s *conformanceSweep, chat string, fields map[string]any) (sessionRun, error) {
	if err := sessionSettle(ctx, s); err != nil {
		return sessionRun{}, err
	}
	body, err := sessionStartBody(ctx, s, chat, fields)
	if err != nil {
		return sessionRun{}, err
	}
	answer, err := s.prerequisite(ctx, "startWorkflowRun", sessionJSON(map[string]string{"id": chat}, body))
	if err != nil {
		return sessionRun{}, err
	}
	run := sessionRun{id: sessionString(answer, "id"), session: chat}
	// Start hooks may stamp the run after answering.
	if err := sessionSettle(ctx, s); err != nil {
		return sessionRun{}, err
	}
	run.revision, err = sessionRunRevision(ctx, s, run.id)
	return run, err
}

// sessionStartFixtureRun starts a fixture workflow on the workflow chat.
func sessionStartFixtureRun(ctx context.Context, s *conformanceSweep, workflowID string, extra map[string]any) (sessionRun, error) {
	if err := sessionRegisterManifests(s); err != nil {
		return sessionRun{}, err
	}
	chat, err := sessionWorkflowChat(ctx, s)
	if err != nil {
		return sessionRun{}, err
	}
	fields := map[string]any{"workflow_id": workflowID, "workflow_version": "1.0.0"}
	for name, value := range extra {
		fields[name] = value
	}
	return sessionStartRun(ctx, s, chat, fields)
}

func sessionPrepareStartRun(ctx context.Context, s *conformanceSweep, _ *conformanceOp) (successInputs, error) {
	chat, err := sessionWorkflowChat(ctx, s)
	if err != nil {
		return successInputs{}, err
	}
	if err := sessionSettle(ctx, s); err != nil {
		return successInputs{}, err
	}
	body, err := sessionStartBody(ctx, s, chat, map[string]any{
		"workflow_id": "plan", "workflow_version": "1.0.1", "request": "Plan the fixture change",
	})
	if err != nil {
		return successInputs{}, err
	}
	return sessionJSON(map[string]string{"id": chat}, body), nil
}

func sessionPrepareGetRun(ctx context.Context, s *conformanceSweep, _ *conformanceOp) (successInputs, error) {
	run, err := sessionOnce(s, "read-run", func() (sessionRun, error) {
		return sessionStartFixtureRun(ctx, s, sessionAdvanceWorkflow, nil)
	})
	if err != nil {
		return successInputs{}, err
	}
	return successInputs{params: map[string]string{"id": run.id}}, nil
}

// sessionPrepareRunReport ends a report-enabled run that delivered a grounded
// completion report.
func sessionPrepareRunReport(ctx context.Context, s *conformanceSweep, _ *conformanceOp) (successInputs, error) {
	runID, err := sessionOnce(s, "report-run", func() (string, error) {
		run, err := sessionStartFixtureRun(ctx, s, sessionReportWorkflow, nil)
		if err != nil {
			return "", err
		}
		if _, err := s.host.Workflows.Manager.Vars.Stamp(ctx, run.id, func(_ context.Context, _ *wire.WorkflowRun, vars map[string]any) (map[string]any, bool, error) {
			return runstate.SetGateSatisfied(vars, "topology_report_delivered", true), true, nil
		}); err != nil {
			return "", err
		}
		if err := s.host.Store.Transcript.AppendMessages(ctx, run.session, wire.Message{
			ID: uuid.NewString(), Role: wire.MessageRoleAssistant, Origin: wire.MessageOriginModel,
			Kind: wire.MessageKindCompletionReport, Content: "The fixture change is complete.",
			CompletionReport: &wire.CompletionReportMeta{Scope: wire.CompletionReportScopeRun, Phase: "done", Headline: "Fixture change complete"},
			Visibility:       wire.MessageVisibilityTranscript, WorkflowRunID: run.id,
			Grounding: &wire.CitationGrounding{Traced: true},
		}); err != nil {
			return "", err
		}
		revision, err := sessionRunRevision(ctx, s, run.id)
		if err != nil {
			return "", err
		}
		if _, err := s.prerequisite(ctx, "cancelWorkflowRun", sessionJSON(map[string]string{"id": run.id}, map[string]any{"expected_revision": revision})); err != nil {
			return "", err
		}
		return run.id, nil
	})
	if err != nil {
		return successInputs{}, err
	}
	return successInputs{params: map[string]string{"id": runID}}, nil
}

// sessionControlRecipe sends a control to a fresh run; before, when set, is
// the control that first moves the run into the state the control acts on.
func sessionControlRecipe(before string) func(context.Context, *conformanceSweep, *conformanceOp) (successInputs, error) {
	return func(ctx context.Context, s *conformanceSweep, _ *conformanceOp) (successInputs, error) {
		run, err := sessionStartFixtureRun(ctx, s, sessionAdvanceWorkflow, nil)
		if err != nil {
			return successInputs{}, err
		}
		if before != "" {
			answer, err := s.prerequisite(ctx, before, sessionJSON(map[string]string{"id": run.id}, map[string]any{"expected_revision": run.revision}))
			if err != nil {
				return successInputs{}, err
			}
			run.revision = sessionInt(answer, "revision")
		}
		return sessionJSON(map[string]string{"id": run.id}, map[string]any{"expected_revision": run.revision}), nil
	}
}

func sessionPrepareTransition(ctx context.Context, s *conformanceSweep, _ *conformanceOp) (successInputs, error) {
	run, err := sessionStartFixtureRun(ctx, s, sessionChoiceWorkflow, map[string]any{"request": "Review the fixture and choose the next step."})
	if err != nil {
		return successInputs{}, err
	}
	return sessionJSON(map[string]string{"id": run.id, "transition_id": "critique"}, map[string]any{"expected_revision": run.revision}), nil
}

func sessionPrepareDecision(ctx context.Context, s *conformanceSweep, _ *conformanceOp) (successInputs, error) {
	run, err := sessionStartFixtureRun(ctx, s, sessionDecisionWorkflow, nil)
	if err != nil {
		return successInputs{}, err
	}
	return sessionJSON(map[string]string{"id": run.id, "phase_id": "confirm"}, map[string]any{"expected_revision": run.revision, "choice": "yes"}), nil
}

func sessionPrepareFeedback(ctx context.Context, s *conformanceSweep, _ *conformanceOp) (successInputs, error) {
	run, err := sessionStartFixtureRun(ctx, s, sessionFeedbackWorkflow, nil)
	if err != nil {
		return successInputs{}, err
	}
	return sessionJSON(map[string]string{"id": run.id, "phase_id": "clarify"}, map[string]any{"expected_revision": run.revision, "response": "Use REST"}), nil
}

// sessionPrepareWorkflowSecret opens a secret ask the way ask_user does and
// answers it with a sentinel the sweep scans every response for.
func sessionPrepareWorkflowSecret(ctx context.Context, s *conformanceSweep, op *conformanceOp) (successInputs, error) {
	run, err := sessionStartFixtureRun(ctx, s, sessionAdvanceWorkflow, nil)
	if err != nil {
		return successInputs{}, err
	}
	ask, err := s.host.Workflows.Manager.Asks.RequestUserInput(s.host.OwnerCtx(s.fixture.t, ctx), run.session, workflowinputs.UserInputRequest{
		Prompt: "Provide the registry key", ResponseType: wire.FeedbackResponseSecret, ToolCallID: "conformance-" + sessionSuffix(),
		Secret: &workflowdef.SecretInputSpec{Name: "Registry key", Purpose: "Publish the fixture", Scope: "chat"},
	})
	if err != nil {
		return successInputs{}, err
	}
	revision, err := sessionRunRevision(ctx, s, run.id)
	if err != nil {
		return successInputs{}, err
	}
	return sessionJSON(map[string]string{"id": run.id, "phase_id": ask.PhaseID}, map[string]any{
		"expected_revision": revision, "secret_value": s.secrets.issue(op.ID + ".secret_value"),
	}), nil
}

// sessionSeedWorkflowRuns gives the fixture chat two runs beside its
// ambient one, then exits the last so the chat returns to ordinary work.
func sessionSeedWorkflowRuns(ctx context.Context, s *conformanceSweep) error {
	if err := sessionRegisterManifests(s); err != nil {
		return err
	}
	var last sessionRun
	for range 2 {
		run, err := sessionStartRun(ctx, s, s.fixture.session.ID, map[string]any{"workflow_id": sessionAdvanceWorkflow, "workflow_version": "1.0.0"})
		if err != nil {
			return err
		}
		last = run
	}
	_, err := s.prerequisite(ctx, "exitWorkflowRun", sessionJSON(map[string]string{"id": last.id}, map[string]any{"expected_revision": last.revision}))
	return err
}

// sessionComposeYAML is the session workflow fixture under a fresh id.
func sessionComposeYAML(id string) ([]byte, error) {
	raw, err := os.ReadFile(sessionRepoFile("lycaon", "test", "contract", "testdata", "workflow", "compose_session_plan.yaml"))
	if err != nil {
		return nil, err
	}
	const fixtureID = "id: hotfix-session\n"
	if !strings.HasPrefix(string(raw), fixtureID) {
		return nil, errors.New("compose fixture no longer starts with its id")
	}
	return []byte("id: " + id + "\n" + strings.TrimPrefix(string(raw), fixtureID)), nil
}

func sessionPrepareCompose(_ context.Context, s *conformanceSweep, _ *conformanceOp) (successInputs, error) {
	body, err := sessionComposeYAML("conformance-compose-" + sessionSuffix())
	if err != nil {
		return successInputs{}, err
	}
	return successInputs{params: map[string]string{"id": s.fixture.session.ID}, body: body, contentType: "application/yaml"}, nil
}

func sessionTemplateBody(workflowID string) map[string]any {
	return map[string]any{"template_id": "hotfix-template", "params": map[string]any{"workflow_id": workflowID}}
}

func sessionPrepareComposeFromTemplate(_ context.Context, s *conformanceSweep, _ *conformanceOp) (successInputs, error) {
	return sessionJSON(map[string]string{"id": s.fixture.session.ID}, sessionTemplateBody("conformance-template-"+sessionSuffix())), nil
}

// sessionPreparePersist composes a chat workflow and saves it under its own
// trigger; the inherited one collides with the bundled plan.
func sessionPreparePersist(ctx context.Context, s *conformanceSweep, _ *conformanceOp) (successInputs, error) {
	id := "conformance-persist-" + sessionSuffix()
	chat := s.fixture.session.ID
	if _, err := s.prerequisite(ctx, "composeWorkflowFromTemplate", sessionJSON(map[string]string{"id": chat}, sessionTemplateBody(id))); err != nil {
		return successInputs{}, err
	}
	return sessionJSON(map[string]string{"id": chat, "workflow_id": id}, map[string]any{"version": "1.0.0", "confirm": true, "trigger": "/" + id}), nil
}

// sessionPrepareApproveBlueprint drives a plan run to its approval phase with
// a valid plan, then approves that plan at the run's revision.
func sessionPrepareApproveBlueprint(ctx context.Context, s *conformanceSweep, _ *conformanceOp) (successInputs, error) {
	chat, err := sessionNewChat(ctx, s, s.fixture.project.ID, string(wire.SessionPostureBuild))
	if err != nil {
		return successInputs{}, err
	}
	run, err := sessionStartRun(ctx, s, chat, map[string]any{"workflow_id": "plan", "workflow_version": "1.0.1", "request": "Plan the fixture change"})
	if err != nil {
		return successInputs{}, err
	}
	if err := sessionDrivePlanToApproval(ctx, s, run.id); err != nil {
		return successInputs{}, err
	}
	current, err := s.host.Workflows.Manager.Store.Runs.Get(ctx, run.id)
	if err != nil {
		return successInputs{}, err
	}
	plan, err := s.host.Workflows.Blueprints.Get(ctx, current.ProjectID, current.BlueprintPath)
	if err != nil {
		return successInputs{}, err
	}
	return sessionJSON(map[string]string{"id": current.ProjectID, "blueprint_id": plan.ID}, map[string]any{
		"workflow_run_id": current.ID, "expected_revision": current.Revision,
		"content_digest": workflowdef.HashBlueprintContent(plan.Content),
	}), nil
}

// sessionDrivePlanToApproval satisfies each plan phase the way a person and
// the agents would, advancing through the route, until approval is pending.
func sessionDrivePlanToApproval(ctx context.Context, s *conformanceSweep, runID string) error {
	workflows := s.host.Workflows.Manager
	for range 8 {
		if err := sessionSettle(ctx, s); err != nil {
			return err
		}
		run, err := workflows.Store.Runs.Get(ctx, runID)
		if err != nil {
			return err
		}
		vars, err := workflows.Store.Runs.GetScaffoldVars(ctx, runID)
		if err != nil {
			return err
		}
		switch phase := run.CurrentPhase; phase {
		case "approve":
			return nil
		case "intake":
			vars["hitl_consulted:intake"] = true
		case "research", "review":
			vars = runstate.SetHostVar(vars, "params."+phase+"_depth", "none")
			vars = runstate.ResolveDepthSkip(vars, phase, phase+"_depth")
			if phase == "review" {
				vars = runstate.SetGateSatisfied(vars, "evidence_passed:plan_review", true)
			}
		case "expand":
			plan, err := s.host.Workflows.Blueprints.Get(ctx, run.ProjectID, run.BlueprintPath)
			if err != nil {
				return err
			}
			if _, err := s.host.Workflows.Blueprints.Store.UpdateContent(ctx, run.ProjectID, run.BlueprintPath, conditionstest.PlanWithTasks, blueprint.ContentDigest(plan.Content)); err != nil {
				return err
			}
		default:
			return fmt.Errorf("plan run rests in phase %q", phase)
		}
		if err := workflows.Store.State.UpdateVars(ctx, run, s.fixture.projectDir, vars); err != nil {
			return err
		}
		revision, err := sessionRunRevision(ctx, s, runID)
		if err != nil {
			return err
		}
		if _, err := s.prerequisite(ctx, "advanceWorkflowRun", sessionJSON(map[string]string{"id": runID}, map[string]any{"expected_revision": revision})); err != nil {
			return err
		}
	}
	return errors.New("plan run did not reach approval")
}

// sessionPrepareResolveCheckpoint opens a content_apply card and rejects it,
// so nothing is written.
func sessionPrepareResolveCheckpoint(ctx context.Context, s *conformanceSweep, _ *conformanceOp) (successInputs, error) {
	before := "conformance\n"
	resp, err := s.host.Sessions.Checkpoints.RequestCheckpoint(ctx, hitl.CheckpointRequest{
		SessionID: s.fixture.session.ID, Kind: wire.CheckpointKindContentApply,
		ContentApply: &hitl.ContentApplyPayload{Tool: "edit", ToolCallID: uuid.NewString(), Path: "README.md", Before: &before, After: "changed\n"},
	})
	if err != nil {
		return successInputs{}, err
	}
	return sessionJSON(map[string]string{"id": s.fixture.session.ID, "checkpoint_id": resp.CheckpointID},
		map[string]any{"kind": string(wire.CheckpointKindContentApply), "decision": string(wire.ContentApplyReject)}), nil
}

// sessionPrepareUnlockChallenge opens the card that would release a value a
// person holds while its chat is locked, and asks presence for its unlock
// option. Presence answers only when the host holds a verification key.
func sessionPrepareUnlockChallenge(ctx context.Context, s *conformanceSweep, _ *conformanceOp) (successInputs, error) {
	chat, err := sessionNewChat(ctx, s, s.fixture.project.ID, string(wire.SessionPostureBuild))
	if err != nil {
		return successInputs{}, err
	}
	recipients := []secretmatch.Recipient{{
		ID: "https://api.example.invalid:443", Label: "https://api.example.invalid",
		Surface: secretmatch.SurfaceHTTPRequest, Kind: secretmatch.DestinationService,
	}}
	action := hitl.ProposedAction{Invocation: hitl.ActionInvocation{Tool: "http_request"}, Scope: hitl.ActionScope{SessionID: chat}}
	held := hitl.HeldRelease{
		ProjectID: s.fixture.project.ID, ChatSessionID: chat, Recipients: recipients,
		Secrets: []hitl.HeldSecret{{SecretID: uuid.NewString(), Version: 1, Name: "Deploy key"}},
	}
	plan, err := hitl.NewUnlockPlan(action, held, &hitl.SecretScreen{
		Surface: string(recipients[0].Surface), DestinationKind: recipients[0].Kind,
		SurfaceLabel: "HTTP request", CanRedact: true, Managed: true, Recipients: recipients,
	})
	if err != nil {
		return successInputs{}, err
	}
	resp, err := s.host.Sessions.Checkpoints.RequestCheckpoint(s.host.OwnerCtx(s.fixture.t, ctx), hitl.CheckpointRequest{
		SessionID: chat, Kind: wire.CheckpointKindToolApproval, Title: hitl.TitleUnlockForThisChat,
		ProposedAction: &action, ApprovalPlan: plan,
	})
	if err != nil {
		return successInputs{}, err
	}
	return sessionJSON(map[string]string{"id": chat, "checkpoint_id": resp.CheckpointID},
		map[string]any{"option_id": "unlock_for_chat", "window_label": "Conformance"}), nil
}

// sessionEnqueueWorker queues a read worker under chat. The sweep runs no
// worker claimers, so it stays pending until canceled.
func sessionEnqueueWorker(ctx context.Context, s *conformanceSweep, chat string) (string, error) {
	if len(s.fixture.project.Roots) == 0 {
		return "", errors.New("the fixture project has no root")
	}
	return s.host.Workers.Queue.Enqueue(ctx, wire.WorkerTask{
		Prompt: "conformance", Brief: "conformance", ParentSessionID: chat, ProjectID: s.fixture.project.ID,
		WorkspaceRootID: s.fixture.project.Roots[0].ID, WorkspacePath: s.fixture.projectDir, AgentType: "implementer",
		Scope: &wire.TaskScope{Mode: wire.TaskScopeModeRead},
	})
}

// sessionSettledWorker queues a worker and cancels it, so no pending worker
// holds a chat that later probes prompt.
func sessionSettledWorker(ctx context.Context, s *conformanceSweep, chat string) (string, error) {
	id, err := sessionEnqueueWorker(ctx, s, chat)
	if err != nil {
		return "", err
	}
	return id, s.host.Workers.Queue.Cancel(ctx, id, nil)
}

func sessionSeedWorkers(ctx context.Context, s *conformanceSweep) error {
	for range 2 {
		if _, err := sessionSettledWorker(ctx, s, s.fixture.session.ID); err != nil {
			return err
		}
	}
	return nil
}

func sessionPrepareCancelWorker(ctx context.Context, s *conformanceSweep, _ *conformanceOp) (successInputs, error) {
	chat, err := sessionWorkflowChat(ctx, s)
	if err != nil {
		return successInputs{}, err
	}
	id, err := sessionEnqueueWorker(ctx, s, chat)
	if err != nil {
		return successInputs{}, err
	}
	return successInputs{params: map[string]string{"id": id}}, nil
}

func sessionPrepareStopWorker(ctx context.Context, s *conformanceSweep, _ *conformanceOp) (successInputs, error) {
	chat, err := sessionWorkflowChat(ctx, s)
	if err != nil {
		return successInputs{}, err
	}
	parent, err := s.host.Store.Sessions.Get(ctx, chat)
	if err != nil {
		return successInputs{}, err
	}
	child, err := s.host.Store.Sessions.CreateChild(ctx, parent, wire.SpawnChildRequest{AgentType: "implementer"})
	if err != nil {
		return successInputs{}, err
	}
	coordinator := workerrecords.Actor{SessionID: chat, Role: workerrecords.RoleCoordinator, PrincipalID: chat}
	created, err := s.host.Workers.Records.CreateWorker(ctx, coordinator, workerrecords.Op{ID: uuid.NewString()}, workerrecords.WorkerSpec{
		Name:           "stop-" + uuid.NewString()[:8],
		AgentType:      "implementer",
		ScopeMode:      "read",
		Charter:        wire.WorkerTaskCharter{Goal: "conformance stop"},
		ChildSessionID: child.ID,
	})
	if err != nil {
		return successInputs{}, err
	}
	jobID, err := s.host.Workers.Queue.Enqueue(ctx, wire.WorkerTask{
		ProjectID: s.fixture.project.ID, ParentSessionID: chat, ChildSessionID: child.ID, AgentType: "implementer",
		ExecutionTarget: wire.ExecutionTargetLocal, Prompt: "conformance stop", Brief: "conformance stop",
	})
	if err != nil {
		return successInputs{}, err
	}
	if _, err := s.host.Workers.Records.AdmitRound(ctx, coordinator, workerrecords.Op{ID: uuid.NewString()}, created.WorkerID, workerrecords.RoundSpec{
		JobID: jobID, ExecutionTarget: "local",
	}); err != nil {
		return successInputs{}, err
	}
	return successInputs{params: map[string]string{"id": created.WorkerID}}, nil
}

// sessionPrepareRestoreWorkspace binds a worker branch on its own chat, as a
// worker's private workspace, and restores it.
func sessionPrepareRestoreWorkspace(ctx context.Context, s *conformanceSweep, _ *conformanceOp) (successInputs, error) {
	type bound struct{ chat, key string }
	ws, err := sessionOnce(s, "restore-workspace", func() (bound, error) {
		t, err := hostRecipeT(s)
		if err != nil {
			return bound{}, err
		}
		// The worker stays pending on a project of its own, so its write
		// scope never holds the fixture project's root.
		dir := s.host.ProjectDir(t, hostRecipeID("conformance-restore"))
		body, err := json.Marshal(map[string]any{"roots": []any{map[string]any{"path": dir}}})
		if err != nil {
			return bound{}, err
		}
		created, err := s.prerequisite(ctx, "createProject", successInputs{body: body, contentType: "application/json"})
		if err != nil {
			return bound{}, err
		}
		var proj wire.Project
		if raw, err := json.Marshal(created); err != nil || json.Unmarshal(raw, &proj) != nil || len(proj.Roots) == 0 {
			return bound{}, fmt.Errorf("the restore project has no root: %v", created)
		}
		root := proj.Roots[0]
		chat, err := sessionNewChat(ctx, s, proj.ID, string(wire.SessionPostureBuild))
		if err != nil {
			return bound{}, err
		}
		// A published branch the workspace manager laid out is the
		// restorable workspace a person reopens.
		jobID := uuid.NewString()
		roots := []projectroot.RootRef{{ID: root.ID, Label: root.Label, Path: root.Path, IsPrimary: true}}
		branch, _, err := s.host.Workers.Workspace.CreateWorkerBranch(ctx, roots, root.ID, jobID)
		if err != nil {
			return bound{}, err
		}
		if _, err := workspace.PublishBranchCheckpoint(ctx, branch.Root); err != nil {
			return bound{}, err
		}
		job, err := s.host.Workers.Queue.Enqueue(ctx, wire.WorkerTask{
			AgentType: "implementer",
			ID:        jobID, Prompt: "conformance", Brief: "conformance", ParentSessionID: chat,
			ProjectID: proj.ID, WorkspacePath: root.Path, WorkspaceRoot: branch.Root,
			Scope: &wire.TaskScope{Mode: wire.TaskScopeModeWrite, Paths: []string{"."}},
		})
		if err != nil {
			return bound{}, err
		}
		if err := workertest.Bind(ctx, s.host.DB, job, branch.Root); err != nil {
			return bound{}, err
		}
		return bound{chat: chat, key: workeridentity.WorkspaceKey(proj.ID, "", job)}, nil
	})
	if err != nil {
		return successInputs{}, err
	}
	return successInputs{params: map[string]string{"id": ws.chat, "workspace_key": ws.key}}, nil
}

func sessionPrepareWorkerChanges(ctx context.Context, s *conformanceSweep, _ *conformanceOp) (successInputs, error) {
	id, err := sessionOnce(s, "changes-worker", func() (string, error) {
		chat, err := sessionWorkflowChat(ctx, s)
		if err != nil {
			return "", err
		}
		return sessionSettledWorker(ctx, s, chat)
	})
	if err != nil {
		return successInputs{}, err
	}
	return successInputs{params: map[string]string{"id": id}}, nil
}

// sessionPrepareDispatchLeg dispatches the pending leg of a fresh delegation;
// an earlier probe may have aborted the fixture one.
func sessionPrepareDispatchLeg(ctx context.Context, s *conformanceSweep, _ *conformanceOp) (successInputs, error) {
	answer, err := s.prerequisite(ctx, "createDelegation", sessionJSON(nil, map[string]any{
		"operation_id": uuid.NewString(), "project_id": s.fixture.project.ID, "task": "Review the fixture README.",
	}))
	if err != nil {
		return successInputs{}, err
	}
	id := sessionString(answer, "id")
	if id == "" {
		return successInputs{}, errors.New("createDelegation answered no id")
	}
	return sessionJSON(map[string]string{"id": id}, map[string]any{}), nil
}

// sessionPrompt sends a prompt to chat and waits for its turn; the prompt's
// operation id names its user message.
func sessionPrompt(ctx context.Context, s *conformanceSweep, chat, text string) (string, error) {
	if err := sessionSettle(ctx, s); err != nil {
		return "", err
	}
	id := uuid.NewString()
	if _, err := s.prerequisite(ctx, "sendPrompt", sessionJSON(map[string]string{"id": chat}, map[string]any{"operation_id": id, "text": text})); err != nil {
		return "", err
	}
	if err := sessionSettle(ctx, s); err != nil {
		return "", err
	}
	// A finished prompt may schedule a follow-up wake that takes the turn lock.
	wiring.WaitForSessionIdleGate(s.fixture.t, s.host, ctx, chat)
	return id, nil
}

// sessionPromptedChat is a fresh chat with one answered prompt to anchor a
// rewind.
func sessionPromptedChat(ctx context.Context, s *conformanceSweep) (string, string, error) {
	chat, err := sessionNewChat(ctx, s, s.fixture.project.ID, string(wire.SessionPostureSpec))
	if err != nil {
		return "", "", err
	}
	anchor, err := sessionPrompt(ctx, s, chat, "change the note")
	return chat, anchor, err
}

func sessionPreparePreviewRewind(ctx context.Context, s *conformanceSweep, _ *conformanceOp) (successInputs, error) {
	chat, anchor, err := sessionPromptedChat(ctx, s)
	if err != nil {
		return successInputs{}, err
	}
	return sessionJSON(map[string]string{"id": chat}, map[string]any{"message_id": anchor}), nil
}

func sessionPrepareRewind(ctx context.Context, s *conformanceSweep, _ *conformanceOp) (successInputs, error) {
	chat, anchor, err := sessionPromptedChat(ctx, s)
	if err != nil {
		return successInputs{}, err
	}
	preview, err := s.prerequisite(ctx, "previewSessionRewind", sessionJSON(map[string]string{"id": chat}, map[string]any{"message_id": anchor}))
	if err != nil {
		return successInputs{}, err
	}
	return sessionJSON(map[string]string{"id": chat}, map[string]any{
		"operation_id": uuid.NewString(), "message_id": anchor, "plan_digest": sessionString(preview, "plan_digest"),
	}), nil
}

// sessionAssistantMessage is a visible assistant reply in the fixture chat.
type sessionAssistantMessage struct{ id, content string }

func sessionReply(ctx context.Context, s *conformanceSweep) (sessionAssistantMessage, error) {
	return sessionOnce(s, "assistant-reply", func() (sessionAssistantMessage, error) {
		msg := sessionAssistantMessage{id: uuid.NewString(), content: "The fixture is described in README.md."}
		err := s.host.Store.Transcript.AppendMessages(ctx, s.fixture.session.ID, wire.Message{
			ID: msg.id, Role: wire.MessageRoleAssistant, Origin: wire.MessageOriginModel,
			Content: msg.content, Visibility: wire.MessageVisibilityTranscript,
		})
		return msg, err
	})
}

func sessionPrepareNavigation(ctx context.Context, s *conformanceSweep, _ *conformanceOp) (successInputs, error) {
	msg, err := sessionReply(ctx, s)
	if err != nil {
		return successInputs{}, err
	}
	return sessionJSON(map[string]string{"id": s.fixture.session.ID}, map[string]any{
		"message_id": msg.id, "content_sha256": sessionstore.NavigationContentHash(msg.content),
	}), nil
}

// sessionPrepareDraftVersions names a coordinator reply as the draft slot.
func sessionPrepareDraftVersions(ctx context.Context, s *conformanceSweep, _ *conformanceOp) (successInputs, error) {
	msg, err := sessionReply(ctx, s)
	if err != nil {
		return successInputs{}, err
	}
	return successInputs{params: map[string]string{"id": s.fixture.session.ID, "slot_id": msg.id}}, nil
}

func sessionPrepareQueueUpdate(ctx context.Context, s *conformanceSweep, _ *conformanceOp) (successInputs, error) {
	chat := s.fixture.session.ID
	queue, err := s.prerequisite(ctx, "getSessionQueue", successInputs{params: map[string]string{"id": chat}})
	if err != nil {
		return successInputs{}, err
	}
	return sessionJSON(map[string]string{"id": chat}, map[string]any{
		"op": "hold", "hold": false, "expected_revision": sessionInt(queue, "revision"),
	}), nil
}

// sessionPrepareCostSummary selects the session scope; the handler requires
// exactly one of session_id or project_id.
func sessionPrepareCostSummary(_ context.Context, s *conformanceSweep, _ *conformanceOp) (successInputs, error) {
	return successInputs{query: map[string]string{"session_id": s.fixture.session.ID}}, nil
}

// sessionProgram is a settled command program, its chat and the revision of
// its receipt document.
type sessionProgram struct{ chat, id, revision string }

// sessionFixtureProgram runs the mock model's readme prompt, whose command
// program the receipt reads address.
func sessionFixtureProgram(ctx context.Context, s *conformanceSweep) (sessionProgram, error) {
	return sessionOnce(s, "program", func() (sessionProgram, error) {
		chat, err := sessionNewChat(ctx, s, s.fixture.project.ID, string(wire.SessionPostureBuild))
		if err != nil {
			return sessionProgram{}, err
		}
		if _, err := sessionPrompt(ctx, s, chat, "read the readme"); err != nil {
			return sessionProgram{}, err
		}
		program := sessionProgram{chat: chat}
		if err := s.host.DB.QueryRowContext(ctx, `SELECT p.id FROM invocation_programs p
			JOIN invocation_receipts r ON r.id = p.parent_receipt_id
			WHERE r.session_id = ? ORDER BY p.started_at DESC LIMIT 1`, chat).Scan(&program.id); err != nil {
			return sessionProgram{}, fmt.Errorf("find the readme command program: %w; %s", err, sessionTurnState(ctx, s, chat))
		}
		document, err := s.prerequisite(ctx, "getCommandReceiptDocument", successInputs{
			params: map[string]string{"id": chat}, query: map[string]string{"scopes": program.id},
		})
		if err != nil {
			return sessionProgram{}, err
		}
		program.revision = sessionString(document, "revision")
		return program, nil
	})
}

func sessionPrepareProgramReceipt(ctx context.Context, s *conformanceSweep, _ *conformanceOp) (successInputs, error) {
	program, err := sessionFixtureProgram(ctx, s)
	if err != nil {
		return successInputs{}, err
	}
	return successInputs{params: map[string]string{"id": program.chat, "program_id": program.id}}, nil
}

func sessionPrepareReceiptDocument(ctx context.Context, s *conformanceSweep, _ *conformanceOp) (successInputs, error) {
	program, err := sessionFixtureProgram(ctx, s)
	if err != nil {
		return successInputs{}, err
	}
	return successInputs{params: map[string]string{"id": program.chat}, query: map[string]string{"scopes": program.id}}, nil
}

func sessionPrepareReceiptSearch(ctx context.Context, s *conformanceSweep, _ *conformanceOp) (successInputs, error) {
	program, err := sessionFixtureProgram(ctx, s)
	if err != nil {
		return successInputs{}, err
	}
	return successInputs{params: map[string]string{"id": program.chat}, query: map[string]string{
		// Every receipt row carries a type field, so a search walks many matches.
		"scopes": program.id, "revision": program.revision, "q": `"type"`,
	}}, nil
}

// sessionPrepareInvocations lists a chat of its own with two answered
// prompts, each a command invocation.
func sessionPrepareInvocations(ctx context.Context, s *conformanceSweep, _ *conformanceOp) (successInputs, error) {
	chat, err := sessionOnce(s, "invocations-chat", func() (string, error) {
		chat, err := sessionNewChat(ctx, s, s.fixture.project.ID, string(wire.SessionPostureBuild))
		if err != nil {
			return "", err
		}
		// The mock model names each pattern's tool call once, and a chat's
		// call ids are unique, so the two prompts use different patterns.
		for _, prompt := range []string{"read the readme", "corpus seed"} {
			if _, err := sessionPrompt(ctx, s, chat, prompt); err != nil {
				return "", err
			}
		}
		var receipts int
		if err := s.host.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM invocation_receipts WHERE session_id = ?`, chat).Scan(&receipts); err != nil {
			return "", err
		}
		if receipts < 2 {
			return "", fmt.Errorf("two command prompts left %d receipts; %s", receipts, sessionTurnState(ctx, s, chat))
		}
		return chat, nil
	})
	return successInputs{params: map[string]string{"id": chat}}, err
}

func sessionBackgroundChat(ctx context.Context, s *conformanceSweep) (string, error) {
	return sessionOnce(s, "background-chat", func() (string, error) {
		return sessionNewChat(ctx, s, s.fixture.project.ID, string(wire.SessionPostureBuild))
	})
}

// sessionStartProcess starts a long-running background process in chat, as
// the command tool does for a background job.
// sessionStartProcess starts a long sleep; each call sleeps a different
// length, because the host refuses a second identical running command.
func sessionStartProcess(ctx context.Context, s *conformanceSweep, chat string) (string, error) {
	seconds := strconv.FormatInt(600+sessionProcesses.Add(1), 10)
	return s.host.Sessions.Manager.Processes.Background.StartPipeline(ctx, bgprocess.PipelineSpec{
		SessionID: chat, ProjectID: s.fixture.project.ID, Runner: hostcmd.NewRunner(), Mode: bgprocess.JobModeBackground,
		Request: hostcmd.Request{
			Launch: exec.HostLaunch("conformance-server"), ProjectDir: s.fixture.projectDir,
			Stages: []exec.Stage{{Name: "sleep", Args: []string{seconds}}},
		},
	})
}

// sessionProcesses numbers the processes the recipes start.
var sessionProcesses atomic.Int64

func sessionPrepareProcessOutput(ctx context.Context, s *conformanceSweep, _ *conformanceOp) (successInputs, error) {
	chat, err := sessionBackgroundChat(ctx, s)
	if err != nil {
		return successInputs{}, err
	}
	handle, err := sessionOnce(s, "output-process", func() (string, error) { return sessionStartProcess(ctx, s, chat) })
	if err != nil {
		return successInputs{}, err
	}
	return successInputs{params: map[string]string{"id": chat, "process_id": handle}}, nil
}

func sessionPrepareStopProcess(ctx context.Context, s *conformanceSweep, _ *conformanceOp) (successInputs, error) {
	chat, err := sessionBackgroundChat(ctx, s)
	if err != nil {
		return successInputs{}, err
	}
	handle, err := sessionStartProcess(ctx, s, chat)
	if err != nil {
		return successInputs{}, err
	}
	return successInputs{params: map[string]string{"id": chat, "process_id": handle}}, nil
}

func sessionPrepareStopProjectProcess(ctx context.Context, s *conformanceSweep, _ *conformanceOp) (successInputs, error) {
	chat, err := sessionBackgroundChat(ctx, s)
	if err != nil {
		return successInputs{}, err
	}
	handle, err := sessionStartProcess(ctx, s, chat)
	if err != nil {
		return successInputs{}, err
	}
	return successInputs{params: map[string]string{"id": s.fixture.project.ID, "process_id": handle}}, nil
}

// sessionPrepareRecording uploads a page-tool recording for a fresh tool call
// in the fixture chat; the call is answered so the transcript stays whole.
func sessionPrepareRecording(ctx context.Context, s *conformanceSweep, _ *conformanceOp) (successInputs, error) {
	chat := s.fixture.session.ID
	messageID, callID := uuid.NewString(), "conformance-call-"+sessionSuffix()
	if err := s.host.Store.Transcript.AppendMessages(ctx, chat,
		wire.Message{
			ID: messageID, Role: wire.MessageRoleAssistant, Origin: wire.MessageOriginModel,
			ToolCalls: []wire.ToolCall{{ID: callID, Name: "page_act", Args: map[string]any{}}},
		},
		wire.Message{
			ID: uuid.NewString(), Role: wire.MessageRoleTool, Content: "recorded", Visibility: wire.MessageVisibilityTranscript,
			ToolResult: &wire.ToolResult{Tool: "page_act", ToolCallID: callID, Content: "ok", Outcome: wire.ToolResultOutcomeCompleted},
		},
	); err != nil {
		return successInputs{}, err
	}
	return successInputs{
		params: map[string]string{"id": chat},
		query: map[string]string{
			"page_id": "conformance-page", "assistant_message_id": messageID, "tool_call_id": callID, "operation_id": uuid.NewString(),
		},
		body: []byte("conformance recording"), contentType: "video/mp4",
	}, nil
}

func sessionRecordingID(ctx context.Context, s *conformanceSweep) (string, error) {
	in, err := sessionPrepareRecording(ctx, s, nil)
	if err != nil {
		return "", err
	}
	answer, err := s.prerequisite(ctx, "createSessionArtifact", in)
	if err != nil {
		return "", err
	}
	id := sessionString(answer, "id")
	if id == "" {
		return "", errors.New("createSessionArtifact answered no id")
	}
	return id, nil
}

func sessionPrepareGetArtifact(ctx context.Context, s *conformanceSweep, _ *conformanceOp) (successInputs, error) {
	id, err := sessionOnce(s, "read-artifact", func() (string, error) { return sessionRecordingID(ctx, s) })
	if err != nil {
		return successInputs{}, err
	}
	return successInputs{params: map[string]string{"id": s.fixture.session.ID, "artifact_id": id}}, nil
}

func sessionPrepareDeleteArtifact(ctx context.Context, s *conformanceSweep, _ *conformanceOp) (successInputs, error) {
	id, err := sessionRecordingID(ctx, s)
	if err != nil {
		return successInputs{}, err
	}
	return successInputs{params: map[string]string{"id": s.fixture.project.ID, "artifact_id": id}}, nil
}

func sessionSeedProjectArtifacts(ctx context.Context, s *conformanceSweep) error {
	for range 2 {
		if _, err := sessionRecordingID(ctx, s); err != nil {
			return err
		}
	}
	return nil
}

// sessionPrepareInvokeSessionCommand invokes the bundled summarize editor
// action on the fixture README.
func sessionPrepareInvokeSessionCommand(ctx context.Context, s *conformanceSweep, _ *conformanceOp) (successInputs, error) {
	frame, err := s.host.Server.Admin.Extensions.Contributions.CaptureContributionFrame(ctx, s.fixture.project.ID, s.fixture.projectDir)
	if err != nil {
		return successInputs{}, err
	}
	if len(s.fixture.project.Roots) == 0 {
		return successInputs{}, errors.New("the fixture project has no root")
	}
	for _, command := range frame.View.Contributions.Commands() {
		resolved, ok := frame.View.Contributions.ResolveCommand(command)
		if !ok || resolved.Action.Kind != wire.ContributionActionEditorAction || !strings.HasSuffix(command.ID, ":editor-verb-summarize") {
			continue
		}
		return sessionJSON(map[string]string{"id": s.fixture.session.ID, "command_id": command.ID}, map[string]any{
			"operation_id": uuid.NewString(), "frame_revision": frame.Revision,
			"context": map[string]any{"path": "README.md", "root_id": s.fixture.project.Roots[0].ID, "start_line": 1, "end_line": 1},
		}), nil
	}
	return successInputs{}, errors.New("the contribution frame has no summarize editor action")
}

// sessionPrepareInvokeProjectCommand invokes the conformance pack's composer
// prefill command.
func sessionPrepareInvokeProjectCommand(ctx context.Context, s *conformanceSweep, _ *conformanceOp) (successInputs, error) {
	frame, err := s.host.Server.Admin.Extensions.Contributions.CaptureContributionFrame(ctx, s.fixture.project.ID, s.fixture.projectDir)
	if err != nil {
		return successInputs{}, err
	}
	return sessionJSON(map[string]string{"id": s.fixture.project.ID, "command_id": "conformance/sweep:prefill"}, map[string]any{
		"operation_id": uuid.NewString(), "frame_revision": frame.Revision,
	}), nil
}

// sessionPrepareResolveChoices loads the conformance pack's MCP choice step.
func sessionPrepareResolveChoices(ctx context.Context, s *conformanceSweep, _ *conformanceOp) (successInputs, error) {
	frame, err := s.host.Server.Admin.Extensions.Contributions.CaptureContributionFrame(ctx, s.fixture.project.ID, s.fixture.projectDir)
	if err != nil {
		return successInputs{}, err
	}
	return sessionJSON(map[string]string{"id": s.fixture.project.ID, "command_id": "conformance/sweep:choose", "step_id": "item"},
		map[string]any{"frame_revision": frame.Revision}), nil
}

// sessionPrepareLandWorktree binds a chat in a committed repository project
// to a worktree; landing it has nothing to land.
func sessionPrepareLandWorktree(ctx context.Context, s *conformanceSweep, _ *conformanceOp) (successInputs, error) {
	t := s.fixture.t
	dir := s.host.ProjectDir(t, "conformance-worktree-"+sessionSuffix())
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("worktree\n"), 0o600); err != nil {
		return successInputs{}, err
	}
	gittest.InitCommit(t, dir, "init")
	created, err := s.prerequisite(ctx, "createProject", sessionJSON(nil, map[string]any{"roots": []any{map[string]any{"path": dir}}}))
	if err != nil {
		return successInputs{}, err
	}
	projectID := sessionString(created, "id")
	chat, err := sessionNewChat(ctx, s, projectID, string(wire.SessionPostureBuild))
	if err != nil {
		return successInputs{}, err
	}
	repos, err := s.prerequisite(ctx, "listGitRepos", successInputs{params: map[string]string{"id": projectID}})
	if err != nil {
		return successInputs{}, err
	}
	repoID := sessionString(repos, "active_repo_id")
	if repoID == "" {
		return successInputs{}, errors.New("the worktree project has no active repository")
	}
	if _, err := s.prerequisite(ctx, "bindGitWorktree", sessionJSON(map[string]string{"id": chat}, map[string]any{
		"repo_id": repoID, "branch": "session/" + chat,
	})); err != nil {
		return successInputs{}, err
	}
	return successInputs{params: map[string]string{"id": chat}}, nil
}

// sessionRepoFile resolves a path from the repository root.
func sessionRepoFile(parts ...string) string {
	root, err := openapi.RepoRoot()
	if err != nil {
		return filepath.Join(parts...)
	}
	return filepath.Join(append([]string{root}, parts...)...)
}

// sessionPrepareWorkerHistory reads a settled worker on the fixture chat's
// roster.
func sessionPrepareWorkerHistory(ctx context.Context, s *conformanceSweep, _ *conformanceOp) (successInputs, error) {
	chat := s.fixture.session.ID
	workerID, err := sessionOnce(s, "history-worker", func() (string, error) { return sessionRosterWorker(ctx, s, chat) })
	if err != nil {
		return successInputs{}, err
	}
	return successInputs{query: map[string]string{"project_id": s.fixture.project.ID, "session_id": chat, "worker": workerID}}, nil
}

// sessionRosterWorker puts a worker with two settled rounds, each with a
// coordinator message, on the chat's roster, as a coordinator's spawn does,
// and returns its durable worker ID, which history resolves on the roster.
func sessionRosterWorker(ctx context.Context, s *conformanceSweep, chat string) (string, error) {
	parent, err := s.host.Store.Sessions.Get(ctx, chat)
	if err != nil {
		return "", err
	}
	child, err := s.host.Store.Sessions.CreateChild(ctx, parent, wire.SpawnChildRequest{AgentType: "implementer"})
	if err != nil {
		return "", err
	}
	coordinator := workerrecords.Actor{SessionID: chat, Role: workerrecords.RoleCoordinator, PrincipalID: chat}
	created, err := s.host.Workers.Records.CreateWorker(ctx, coordinator, workerrecords.Op{ID: uuid.NewString()}, workerrecords.WorkerSpec{
		Name: "conformance-scout", AgentType: "implementer", ScopeMode: "read", Charter: wire.WorkerTaskCharter{Goal: "conformance"}, ChildSessionID: child.ID,
	})
	if err != nil {
		return "", err
	}
	// Cancelling a round's job settles it, so the worker can take the next.
	for range 2 {
		job, err := s.host.Workers.Queue.Enqueue(ctx, wire.WorkerTask{
			ProjectID: s.fixture.project.ID, ParentSessionID: chat, ChildSessionID: child.ID, AgentType: "implementer",
			ExecutionTarget: wire.ExecutionTargetLocal, Prompt: "conformance", Brief: "conformance",
		})
		if err != nil {
			return "", err
		}
		if _, err := s.host.Workers.Records.AdmitRound(ctx, coordinator, workerrecords.Op{ID: uuid.NewString()}, created.WorkerID, workerrecords.RoundSpec{
			JobID: job, ExecutionTarget: "local",
		}); err != nil {
			return "", err
		}
		// A running round takes the coordinator's message, which history pages.
		if _, err := s.host.Workers.Records.AppendMessage(ctx, coordinator, workerrecords.Op{ID: uuid.NewString()}, created.WorkerID, workerrecords.MessageSpec{
			Body: "conformance",
		}); err != nil {
			return "", err
		}
		if err := s.host.Workers.Queue.Cancel(ctx, job, nil); err != nil {
			return "", err
		}
	}
	return created.WorkerID, nil
}

// sessionTurnState names why a chat may not have run a prompt: its status,
// receipts, queue and newest messages.
func sessionTurnState(ctx context.Context, s *conformanceSweep, chat string) string {
	var status string
	if err := s.host.DB.QueryRowContext(ctx, `SELECT status FROM sessions WHERE id = ?`, chat).Scan(&status); err != nil {
		status = err.Error()
	}
	queue, err := s.prerequisite(ctx, "getSessionQueue", successInputs{params: map[string]string{"id": chat}})
	queued := fmt.Sprint(queue)
	if err != nil {
		queued = err.Error()
	}
	receipts := diagnosticRows(ctx, s.host.DB, `SELECT tool_name, status FROM invocation_receipts WHERE session_id = ? ORDER BY started_at`, chat,
		func(a, b string) string { return a + "=" + b })
	messages := diagnosticRows(ctx, s.host.DB, `SELECT m.role, m.content FROM messages m JOIN session_entries e ON e.id = m.entry_id
		WHERE m.session_id = ? ORDER BY e.ord DESC LIMIT 4`, chat,
		func(role, content string) string { return fmt.Sprintf("%s %.80q", role, content) })
	return fmt.Sprintf("the chat is %s with receipts %v, queue %s and newest messages %v", status, receipts, queued, messages)
}

// diagnosticRows formats each two-column row a failure message reports; a read
// error is reported in place of the rows it hid.
func diagnosticRows(ctx context.Context, conn interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, query, chat string, format func(a, b string) string) []string {
	rows, err := conn.QueryContext(ctx, query, chat)
	if err != nil {
		return []string{"unreadable: " + err.Error()}
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var a, b string
		if rows.Scan(&a, &b) == nil {
			out = append(out, format(a, b))
		}
	}
	if err := rows.Err(); err != nil {
		out = append(out, "unreadable: "+err.Error())
	}
	return out
}
