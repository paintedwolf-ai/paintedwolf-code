package wiring

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/citationmd"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/noticeerr"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session/workeradmission"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/oartest"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

var errUnreadable = errors.New("store cannot be read")

const (
	readRun      = "run"
	readWorkflow = "workflow"
	readVars     = "variables"
	// The run is read, and its workflow does not have the phase it names.
	readPhase = "phase"
)

// unreadableRuns fails the one read it names.
type unreadableRuns struct {
	runstate.RunsRepository
	failing string
}

func (r *unreadableRuns) fail(read string) error {
	if r.failing == read {
		return errUnreadable
	}
	return nil
}

func (r *unreadableRuns) ActiveBySession(ctx context.Context, sessionID string) (*api.WorkflowRun, error) {
	if err := r.fail(readRun); err != nil {
		return nil, err
	}
	run, err := r.RunsRepository.ActiveBySession(ctx, sessionID)
	if run != nil && r.failing == readPhase {
		run.CurrentPhase = "gone"
	}
	return run, err
}

func (r *unreadableRuns) RunManifest(ctx context.Context, runID string) (string, error) {
	if err := r.fail(readWorkflow); err != nil {
		return "", err
	}
	return r.RunsRepository.RunManifest(ctx, runID)
}

func (r *unreadableRuns) GetScaffoldVars(ctx context.Context, runID string) (map[string]any, error) {
	if err := r.fail(readVars); err != nil {
		return nil, err
	}
	return r.RunsRepository.GetScaffoldVars(ctx, runID)
}

// Whatever a workflow phase would restrict is held with the failed read as its
// reason while the restriction cannot be read, and is free of it once it can.
func TestUnreadWorkflowPolicyHoldsWhatItGoverns(t *testing.T) {
	manifest := workflowdef.FinalizeManifest(workflowdef.Manifest{
		ID: "governed", Version: "1.0.0",
		PhaseDefs: []workflowdef.PhaseDef{{
			ID: "work", CompleteWhen: "gates_satisfied", Next: "report",
			Gates:        []string{"evidence_passed:verify", "evidence_passed:review"},
			ReviewLoop:   &workflowdef.ReviewLoopDef{EvidenceKey: "review"},
			ParallelTask: &workflowdef.ParallelTask{MaxWorkers: 1, MaxReadWorkers: 1, MaxWriteWorkers: 1},
		}, {
			ID: "report", Gates: []string{"topology_report_delivered"}, CompleteWhen: "gates_satisfied",
		}},
	})
	h := BuildForTest(t, WithoutCoordinatorLoop(), WithManifestRegistry(map[string]workflowdef.Manifest{"governed@1.0.0": manifest}))
	ctx := h.OwnerCtx(t, t.Context())
	sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, h.ProjectDir(t, "governed"))
	testutil.FailErr(t, "create session", err)
	manager := h.Workflows.Manager
	_, err = manager.Starts.StartHuman(ctx, sess.ID, api.StartWorkflowRunRequest{WorkflowID: manifest.ID, WorkflowVersion: manifest.Version, Request: "Do the work."})
	testutil.FailErr(t, "start run", err)

	runs := &unreadableRuns{RunsRepository: manager.Store.Runs}
	manager.Policy.Runs, manager.Ambient.Runs, manager.Resolver.Runs = runs, runs, runs

	host := h.Sessions.Manager
	guards := host.Coordinator.Guards
	draft := guidance.ParseCloseoutDraft("Done.", citationmd.Options{})
	const surface = "implement_investigate"
	refusal := func(reject *guidance.Refusal, blocked bool) error {
		if !blocked || reject == nil {
			return nil
		}
		return reject
	}
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "load tool profiles", err)
	reader, err := prompts.NewReader(prompts.HostFacts{Profiles: profiles, RootCount: 1}, prompts.TurnProjection{ProfileID: prompts.CoordinatorProfileID, Declared: true})
	testutil.FailErr(t, "build coordinator reader", err)
	places := map[string]struct {
		reads []string
		ask   func() error
	}{
		"finish without a review verdict": {[]string{readRun, readWorkflow, readVars, readPhase}, func() error {
			return refusal(guards.MissingVerdict(ctx, sess, true, true))
		}},
		"finish before the report phase": {[]string{readRun, readWorkflow, readPhase}, func() error {
			return refusal(guards.BeforeReportPhase(ctx, sess, draft, surface, true))
		}},
		"finish without the phase's check": {[]string{readRun, readWorkflow, readPhase}, func() error {
			return refusal(guards.SourceEvidence(ctx, sess, nil, draft.Verification, surface, true))
		}},
		"task dispatch": {[]string{readRun, readWorkflow, readPhase}, func() error {
			return workeradmission.ObserveTaskDispatch(ctx, guards.WorkerAdmission(), sess, workeradmission.TaskIdentity{}, oartest.ToolCallContext("task", nil))
		}},
		"task while a question may be open": {[]string{readRun, readWorkflow, readVars, readPhase}, func() error {
			_, _, err := guards.BeforeTool(ctx, sess, nil, "task", TaskToolArgs(orchestration.ProfilePathExplorer, "Read the project.", "."))
			return err
		}},
		"plan prerequisite": {[]string{readRun, readWorkflow, readPhase}, func() error {
			_, err := guards.ProgramProgressState(ctx, sess.ID)
			return err
		}},
		"tool profile": {[]string{readRun, readWorkflow, readPhase}, func() error {
			_, err := host.Profiles.PromptToolProfile(ctx, sess)
			return err
		}},
		"tool breadth": {[]string{readRun, readWorkflow}, func() error {
			_, err := host.ToolContext.Build(ctx, sess, prompts.CoordinatorProfileID, inject.Machine{})
			return err
		}},
		"gate guidance": {[]string{readRun, readWorkflow, readPhase}, func() error {
			_, err := host.Coordinator.Guidance.GateObligations(ctx, sess.ID, inject.CoordinatorTurnFrame{}, reader)
			return err
		}},
	}
	for _, failing := range []string{"", readRun, readWorkflow, readVars, readPhase, ""} {
		runs.failing = failing
		for name, place := range places {
			var unread *noticeerr.UnreadError
			held := errors.As(place.ask(), &unread)
			if want := slices.Contains(place.reads, failing); held != want {
				t.Errorf("%s held for the failed read = %v while the %q read fails, want %v", name, held, failing, want)
			}
		}
	}
}
