package review

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	runstate "github.com/lycaon/lycaon/internal/workflow/runstate"
	workflowvalidation "github.com/lycaon/lycaon/internal/workflow/validation"
	"github.com/lycaon/lycaon/pkg/api"
)

type verdictOperationContextKey struct{}

func WithOperationID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, verdictOperationContextKey{}, strings.TrimSpace(id))
}

// RecordReviewLoopVerdict applies one structured review result.
func (m *Verdicts) RecordReviewLoopVerdict(
	ctx context.Context,
	sessionID string,
	verdict map[string]string,
	citedEvidence []api.CitationGroundingCitedEvidence,
	citedURLs []string,
) (runstate.ReviewOutcome, error) {
	if m == nil || strings.TrimSpace(sessionID) == "" {
		return runstate.ReviewOutcome{}, nil
	}
	operationID, _ := ctx.Value(verdictOperationContextKey{}).(string)
	if operationID == "" {
		operationID = uuid.NewString()
	}
	_, inputDigest, err := encodeSubmission(runstate.VerdictSubmission{SessionID: sessionID, Verdict: verdict, Cited: citedEvidence, CitedURLs: citedURLs})
	if err != nil {
		return runstate.ReviewOutcome{}, err
	}
	replay, err := m.resolveVerdictReplay(ctx, operationID, inputDigest)
	if err != nil {
		return runstate.ReviewOutcome{}, err
	}
	if replay.Replayed {
		return replay.Outcome, nil
	}
	target, err := m.resolveVerdictTarget(ctx, sessionID, operationID, replay.Pending)
	if err != nil {
		return runstate.ReviewOutcome{}, err
	}
	if target.Converged {
		return runstate.ReviewOutcome{}, nil
	}
	unlockVars := m.Vars.LockOnce(target.Run.ID)
	defer unlockVars()
	decided, err := m.decideVerdict(ctx, target, operationID, runstate.VerdictSubmission{SessionID: sessionID, Verdict: verdict, Cited: citedEvidence, CitedURLs: citedURLs})
	if err != nil {
		return runstate.ReviewOutcome{}, err
	}
	stored, _, err := m.Records.PrepareVerdictOperation(ctx, decided.op)
	if err != nil {
		return decided.Outcome, err
	}
	decided.op = *stored
	if err := m.Records.CommitVerdictOperation(ctx, decided.op, decided.Run, decided.projectDir, decided.vars, decided.Outcome); err != nil {
		if rejection := toolrejection.AsToolReject(err); rejection != nil && rejection.Code == policycode.SubmitVerdictReviewContextChanged {
			if resolveErr := m.Records.ResolveVerdictOperationDiverged(ctx, operationID, rejection.Code.String()); resolveErr != nil {
				return decided.Outcome, resolveErr
			}
			out := decided.Outcome
			out.Valid, out.Terminal, out.CoverageIssue = false, false, rejection
			return out, nil
		}
		return decided.Outcome, err
	}
	decided.release = unlockVars
	return decided.Outcome, decided.FollowUp(ctx)
}

// VerdictDecision is a judged verdict that is not committed yet. It holds the
// run's variables until Release, so that what was judged is still true when it is
// committed.
//
// What follows the commit may be lost with the host. The committed operation says
// that its evidence is unpublished, and RecoverVerdictOperations picks it up.
type VerdictDecision struct {
	// Run is the run that the verdict is about.
	Run     *api.WorkflowRun
	Loop    workflowdef.ReviewLoopDef
	Outcome runstate.ReviewOutcome

	decision   string
	service    *Verdicts
	op         runstate.VerdictOperation
	projectDir string
	vars       map[string]any
	release    func()
}

// CommitTx records the verdict in the caller's transaction. The caller calls
// Announce and FollowUp once that has committed.
func (d *VerdictDecision) CommitTx(ctx context.Context, tx *sql.Tx) error {
	op, err := d.service.Records.RecordVerdictTx(ctx, tx, d.op, d.Run, d.projectDir, d.vars, d.Outcome)
	if err == nil {
		d.op = op
	}
	return err
}

// Announce delivers the events that CommitTx wrote.
func (d *VerdictDecision) Announce() { d.service.Records.Announce() }

// Release unlocks the run's variables. It may be called more than once.
func (d *VerdictDecision) Release() {
	if d.release != nil {
		d.release()
		d.release = nil
	}
}

// FollowUp publishes the evidence of the committed verdict and lets the run go
// on. It releases the decision once the evidence is out.
func (d *VerdictDecision) FollowUp(ctx context.Context) error {
	defer d.Release()
	m, out, op := d.service, d.Outcome, d.op
	op.Status = runstate.VerdictOperationCommitted
	if err := m.publishVerdictEvidence(ctx, op, out); err != nil {
		return err
	}
	d.Release()
	if out.Terminal {
		_, err := m.Phases.TryAutoAdvance(ctx, d.Run.ID)
		return err
	}
	sessionID := d.Run.SessionID
	if !out.Valid {
		// Only an exceeded iteration cap requests a decision.
		if out.IterationCapExceeded {
			m.notifyReviewLoopHeld(ctx, sessionID, true)
		}
		return nil
	}
	if d.Loop.FollowupAttempts > 0 {
		return nil
	}
	switch {
	case out.Attempt < reviewLoopIterationCap(d.Loop):
		m.notifyReviewLoopHeld(ctx, sessionID, false)
	case out.Attempt == reviewLoopIterationCap(d.Loop):
		m.notifyReviewLoopHeld(ctx, sessionID, true)
	}
	return nil
}

// decideVerdict judges a submission against the review that target names. The
// caller has locked the run's variables.
func (m *Verdicts) decideVerdict(ctx context.Context, target verdictTarget, operationID string, in runstate.VerdictSubmission) (*VerdictDecision, error) {
	inputRaw, inputDigest, err := encodeSubmission(in)
	if err != nil {
		return nil, err
	}
	active, rl, key := target.Run, target.Loop, target.Key
	verdict, citedEvidence, citedURLs := in.Verdict, in.Cited, in.CitedURLs
	vars, err := m.Runs.GetScaffoldVars(ctx, active.ID)
	if err != nil {
		return nil, err
	}

	checked, err := m.validateReviewSubmission(ctx, active, rl, verdict, vars, citedEvidence, citedURLs)
	if err != nil {
		return nil, err
	}
	out, questionVars := checked.Outcome, checked.Vars
	if len(out.AcceptedWorkerJobs) > 0 {
		if m.WorkerJobsSettled == nil {
			return nil, fmt.Errorf("verdict worker result reader unavailable")
		}
		ready, err := m.WorkerJobsSettled(ctx, active.SessionID, out.AcceptedWorkerJobs)
		if err != nil {
			return nil, err
		}
		if !ready {
			return nil, &toolrejection.ToolReject{Code: policycode.SubmitVerdictReviewContextChanged, Data: map[string]any{"action": "refresh_context"}}
		}
	}
	var committedVars map[string]any
	attemptSoFar := runstate.ReviewLoopAttempt(vars, active.CurrentPhase)
	out.EvidenceAttempt = attemptSoFar
	switch {
	case out.Valid && workflowvalidation.ReviewLoopVerdictTerminal(rl, verdict):
		out.Terminal = true
		out.Attempt = attemptSoFar
		committedVars = runstate.StampReviewVerdict(questionVars, key, verdict)
		committedVars = runstate.SatisfyGateInVars(committedVars, "evidence_passed:"+key)
	case out.Valid && rl.FollowupAttempts > 0:
		committedVars = questionVars
		out.Attempt = attemptSoFar
	case out.Valid && attemptSoFar >= reviewLoopIterationCap(rl):
		// Exhausted review rounds retain the current phase.
		out.Valid = false
		out.IterationCapExceeded = true
		out.Attempt = attemptSoFar
	case out.Valid:
		committedVars = runstate.BumpReviewLoopAttempt(vars, active.CurrentPhase)
		out.Attempt = runstate.ReviewLoopAttempt(committedVars, active.CurrentPhase)
	}
	if out.Valid && committedVars != nil {
		committedVars, err = runstate.ResolveReviewRepair(committedVars, active.CurrentPhase)
		if err != nil {
			return nil, err
		}
	}
	evidenceID := uuid.NewSHA1(uuid.NameSpaceOID, []byte("verdict-evidence:"+operationID)).String()
	op := runstate.VerdictOperation{
		ToolCallID: operationID, RunID: active.ID, SourceRevision: active.Revision,
		Phase: active.CurrentPhase, InputDigest: inputDigest, EvidenceRecordID: evidenceID, EvidenceJSON: string(inputRaw),
	}
	return &VerdictDecision{
		Run: active, Loop: rl, Outcome: out, service: m, op: op, vars: committedVars,
		projectDir: m.Resolver.ProjectDirForRun(ctx, active),
	}, nil
}

func encodeSubmission(in runstate.VerdictSubmission) (raw []byte, digest string, err error) {
	raw, err = json.Marshal(in)
	if err != nil {
		return nil, "", err
	}
	sum := sha256.Sum256(raw)
	return raw, hex.EncodeToString(sum[:]), nil
}

// verdictReplay carries a committed result or resumable receipt.
type verdictReplay struct {
	Outcome  runstate.ReviewOutcome
	Replayed bool
	Pending  *runstate.VerdictOperation
}

func (m *Verdicts) resolveVerdictReplay(ctx context.Context, operationID, inputDigest string) (verdictReplay, error) {
	existing, ok, err := m.Records.GetVerdictOperation(ctx, operationID)
	if err != nil || !ok {
		return verdictReplay{}, err
	}
	if existing.InputDigest != inputDigest {
		return verdictReplay{}, fmt.Errorf("submit_verdict tool call %s: %w", operationID, runstate.ErrOperationConflict)
	}
	switch {
	case existing.Status == runstate.VerdictOperationCommitted:
		var replayed runstate.ReviewOutcome
		if err := json.Unmarshal([]byte(existing.ResponseJSON), &replayed); err != nil {
			return verdictReplay{}, err
		}
		if err := m.publishVerdictEvidence(ctx, *existing, replayed); err != nil {
			return verdictReplay{}, err
		}
		if replayed.Terminal {
			_, _ = m.Phases.TryAutoAdvance(ctx, existing.RunID)
		}
		return verdictReplay{Outcome: replayed, Replayed: true}, nil
	case existing.Status == runstate.VerdictOperationDiverged:
		return verdictReplay{}, fmt.Errorf("submit_verdict tool call %s can no longer apply: %s", operationID, existing.Error)
	case existing.Status.Pending():
		return verdictReplay{Pending: existing}, nil
	}
	return verdictReplay{}, nil
}

// verdictTarget identifies the active review loop for a verdict.
type verdictTarget struct {
	Run       *api.WorkflowRun
	Loop      workflowdef.ReviewLoopDef
	Key       string
	Converged bool
}

func (m *Verdicts) resolveVerdictTarget(
	ctx context.Context,
	sessionID string,
	operationID string,
	pending *runstate.VerdictOperation,
) (verdictTarget, error) {
	converge := func(reason string) (verdictTarget, error) {
		if pending == nil {
			return verdictTarget{Converged: true}, nil
		}
		return verdictTarget{Converged: true}, m.Records.ResolveVerdictOperationDiverged(ctx, operationID, reason)
	}
	active, err := m.Runs.ActiveBySession(ctx, sessionID)
	if err != nil {
		return verdictTarget{}, err
	}
	if active == nil {
		return converge("session has no active workflow run")
	}
	if pending != nil && (pending.RunID != active.ID || pending.Phase != active.CurrentPhase) {
		return converge(fmt.Sprintf("prepared for run %s phase %s; active is run %s phase %s",
			pending.RunID, pending.Phase, active.ID, active.CurrentPhase))
	}
	if pending != nil && pending.SourceRevision != active.Revision {
		// Rebase a prepared verdict after same-phase revision changes.
		if err := m.Records.RebaseVerdictOperation(ctx, operationID, active.Revision); err != nil {
			return verdictTarget{}, err
		}
	}
	manifest, err := m.Resolver.ForRun(ctx, active)
	if err != nil {
		return verdictTarget{}, err
	}
	def, err := manifest.CurrentPhase(active)
	if err != nil {
		return verdictTarget{}, err
	}
	if def.ReviewLoop == nil {
		return converge("phase " + active.CurrentPhase + " no longer carries a review loop")
	}
	rl := *def.ReviewLoop
	key := strings.TrimSpace(rl.EvidenceKey)
	if key == "" {
		return converge("phase " + active.CurrentPhase + " review loop has no evidence key")
	}
	return verdictTarget{Run: active, Loop: rl, Key: key}, nil
}

// allVerdictCitations flattens the top-level citation channel with every
// claims-typed field's per-claim citations for one grounding audit.
func allVerdictCitations(
	rl workflowdef.ReviewLoopDef,
	verdict map[string]string,
	cited []api.CitationGroundingCitedEvidence,
) []api.CitationGroundingCitedEvidence {
	out := append([]api.CitationGroundingCitedEvidence(nil), cited...)
	claims, err := workflowvalidation.ParseVerdictClaims(rl, verdict)
	if err != nil {
		return out
	}
	for _, list := range claims {
		for _, claim := range list {
			out = append(out, claim.CitedEvidence...)
		}
	}
	if review, err := workflowvalidation.ParseVerdictCoverage(rl, verdict); err == nil && review != nil {
		for _, assessment := range review.Assessments {
			out = append(out, assessment.CitedEvidence...)
		}
	}
	return out
}

// defaultReviewLoopIterationCap bounds NEEDS_* re-loops when a phase omits iteration_cap.
const defaultReviewLoopIterationCap = 2

func reviewLoopIterationCap(rl workflowdef.ReviewLoopDef) int {
	if rl.FollowupAttempts > 0 {
		return 0
	}
	if rl.IterationCap > 0 {
		return rl.IterationCap
	}
	return defaultReviewLoopIterationCap
}

// Explicit runs own phase reviews; ambient runs use the current user intent.
func (m *Verdicts) missingReviewAgents(ctx context.Context, run *api.WorkflowRun, required []string) []string {
	if len(required) == 0 {
		return nil
	}
	if m == nil || m.WorkerTasks == nil {
		return append([]string(nil), required...)
	}
	tasks, err := m.WorkerTasks(ctx, run.ID)
	if err != nil {
		return append([]string(nil), required...)
	}
	var since time.Time
	ambient := runstate.IsAmbientRun(run)
	if ambient {
		if m.TranscriptStore == nil {
			return append([]string(nil), required...)
		}
		history, err := m.TranscriptStore.GetMessages(ctx, run.SessionID)
		if err != nil {
			return append([]string(nil), required...)
		}
		if boundary := api.UserIntentBoundary(history); boundary > 0 {
			since = history[boundary-1].CreatedAt
		}
	}
	present := map[string]bool{}
	for _, task := range tasks {
		inScope := task.WorkflowRunID == run.ID && task.WorkflowPhase == run.CurrentPhase
		if ambient {
			inScope = !task.CreatedAt.Before(since)
		}
		if inScope && api.WorkerReviewSucceeded(task) {
			present[task.AgentType] = true
		}
	}
	var missing []string
	for _, agent := range required {
		if !present[agent] {
			missing = append(missing, agent)
		}
	}
	return missing
}

func (m *Verdicts) notifyReviewLoopHeld(ctx context.Context, sessionID string, decisionRequired bool) {
	if m != nil && m.OnReviewLoopHeld != nil {
		m.OnReviewLoopHeld(ctx, sessionID, decisionRequired)
	}
}
