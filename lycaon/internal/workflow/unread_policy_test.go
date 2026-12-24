package workflow

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session/workflowfacts"
	"github.com/lycaon/lycaon/internal/spawn"
	"github.com/lycaon/lycaon/internal/testutil"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// policyRuns answers with a stored workflow and fails the reads it is told to.
type policyRuns struct {
	runstate.RunsRepository
	manifest                     string
	runErr, manifestErr, varsErr error
}

func (r *policyRuns) ActiveBySession(ctx context.Context, sessionID string) (*api.WorkflowRun, error) {
	if r.runErr != nil {
		return nil, r.runErr
	}
	return r.RunsRepository.ActiveBySession(ctx, sessionID)
}

func (r *policyRuns) RunManifest(context.Context, string) (string, error) {
	return r.manifest, r.manifestErr
}

func (r *policyRuns) GetScaffoldVars(ctx context.Context, runID string) (map[string]any, error) {
	if r.varsErr != nil {
		return nil, r.varsErr
	}
	return r.RunsRepository.GetScaffoldVars(ctx, runID)
}

// Every answer about the active phase is the workflow's own or an error. An
// unread workflow is never answered as a session without one.
func TestWorkflowPolicyIsKnownOrAnError(t *testing.T) {
	type reads struct{ manifest, vars bool }
	ctx := t.Context()
	mgr, _, _, _ := testManager(t)
	policy, ambient := mgr.Policy, mgr.Ambient
	readers := map[string]struct {
		read     func(sessionID string) (any, error)
		declared any
		absent   any
		uses     reads
	}{
		"allowed agents": {func(id string) (any, error) { return policy.AllowedAgents(ctx, id) },
			[]string{"code-reviewer"}, spawn.AmbientAllowedAgents(), reads{manifest: true}},
		"agent tool access": {func(id string) (any, error) { return policy.AgentToolAccess(ctx, id, "code-reviewer") },
			sandbox.ToolAccessAll, sandbox.ToolAccessProfile, reads{manifest: true}},
		"current phase": {func(id string) (any, error) { return policy.CurrentPhase(ctx, id) },
			"ingest", "", reads{}},
		"review loop": {func(id string) (any, error) { return policy.ActivePhaseHasReviewLoop(ctx, id) },
			true, false, reads{manifest: true}},
		"review verdict": {func(id string) (any, error) { return policy.ActiveReviewVerdictPending(ctx, id) },
			true, false, reads{manifest: true, vars: true}},
		"required evidence": {func(id string) (any, error) { return policy.ActivePhaseRequiresEvidence(ctx, id, "review") },
			true, false, reads{manifest: true}},
		"report phase": {func(id string) (any, error) { return policy.ReportPhase(ctx, id) },
			workflowfacts.ReportPhase{Phase: "ingest", Declared: true, Ahead: true}, workflowfacts.ReportPhase{}, reads{manifest: true}},
		"obligations": {func(id string) (any, error) { return policy.PendingObligations(ctx, id) },
			workflowfacts.PendingObligations{Phase: "ingest", Kinds: []string{"scan"}}, workflowfacts.PendingObligations{}, reads{manifest: true, vars: true}},
		"coordinator profile and rules": {func(id string) (any, error) { return policy.ActiveManifest(ctx, id) },
			workflowfacts.ActiveWorkflowManifest{CoordinatorProfile: "reviewer", Rules: []string{"evidence"}, HostPhaseAdvance: true},
			workflowfacts.ActiveWorkflowManifest{}, reads{manifest: true}},
		"worker limits": {func(id string) (any, error) { return ambient.ParallelTaskLimits(ctx, id) },
			workflowfacts.ParallelTaskLimits{Total: 3, Read: 2, Write: 1}, workflowfacts.ParallelTaskLimits{}, reads{manifest: true}},
		"touch paths": {func(id string) (any, error) { return ambient.PhaseTouchPaths(ctx, id) },
			[]string{"src/**"}, []string(nil), reads{manifest: true}},
	}

	plain := obligationTestManifest()
	mgr.Resolver.Overlay = workflowdef.NewRegistry(map[string]workflowdef.Manifest{"obligationtest@1.0.0": plain})
	wireTestObligation(t, mgr, &stubWorkflowObligation{status: api.WorkflowRunObligation{Kind: "scan", Status: api.ObligationStatusPending}})
	_, err := startRun(ctx, mgr, "sess-1", "obligationtest", "1.0.0")
	testutil.FailErr(t, "start run", err)

	declared := plain
	declared.AllowedAgents = []string{"code-reviewer"}
	declared.AgentToolAccess = map[string]sandbox.ToolAccess{"code-reviewer": sandbox.ToolAccessAll}
	declared.CoordinatorProfile = "reviewer"
	declared.Rules = []string{"evidence"}
	phase := plain.PhaseDefs[0]
	phase.Gates = append([]string{"evidence_passed:review"}, phase.Gates...)
	phase.ReviewLoop = &workflowdef.ReviewLoopDef{EvidenceKey: "review"}
	phase.ParallelTask = &workflowdef.ParallelTask{MaxWorkers: 3, MaxReadWorkers: 2, MaxWriteWorkers: 1}
	phase.TouchPaths = []string{"src/**"}
	report := plain.PhaseDefs[1]
	report.Gates = []string{"topology_report_delivered"}
	declared.PhaseDefs = []workflowdef.PhaseDef{phase, report}
	stored, err := workflowdef.EncodeRunManifest(declared)
	testutil.FailErr(t, "store workflow", err)
	runs := &policyRuns{RunsRepository: mgr.Store.Runs, manifest: stored}
	policy.Runs, ambient.Runs, mgr.Resolver.Runs = runs, runs, runs

	unread := errors.New("store cannot be read")
	for name, reader := range readers {
		t.Run(name, func(t *testing.T) {
			*runs = policyRuns{RunsRepository: mgr.Store.Runs, manifest: stored}
			answers := func(sessionID string, want any) {
				t.Helper()
				if got, err := reader.read(sessionID); err != nil || !reflect.DeepEqual(got, want) {
					t.Fatalf("%q: got %#v, %v; want %#v", sessionID, got, err, want)
				}
			}
			fails := func(read string, slot *error) {
				t.Helper()
				*slot = unread
				defer func() { *slot = nil }()
				if got, err := reader.read("sess-1"); !errors.Is(err, unread) {
					t.Fatalf("unread %s: got %#v, %v", read, got, err)
				}
			}
			answers("sess-1", reader.declared)
			answers("another", reader.absent)
			fails("run", &runs.runErr)
			if reader.uses.manifest {
				fails("workflow", &runs.manifestErr)
			}
			if reader.uses.vars {
				fails("variables", &runs.varsErr)
			}
			answers("sess-1", reader.declared)
		})
	}
}
