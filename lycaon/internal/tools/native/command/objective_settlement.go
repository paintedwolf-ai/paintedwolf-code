package command

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/runeclamp"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

var settlementSecretMatcher = sync.OnceValues(func() (*secretmatch.Matcher, error) {
	return secretmatch.BuildMatcher(secretmatch.Bundled())
})

// screenSettlementText redacts URL credentials and catalog secret patterns
// before any verification display name or subject is persisted.
func screenSettlementText(ctx context.Context, text string) string {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return ""
	}
	out, _ := secretmatch.RedactURLCredentials(trimmed)
	matcher, err := settlementSecretMatcher()
	if err != nil || matcher == nil {
		return "[REDACTED]"
	}
	out, _ = matcher.ProjectLabeledWhere(ctx, "", out, nil)
	return runeclamp.ClampBytes(strings.TrimSpace(out), 240)
}

// TerminalOccurrenceKey returns the canonical idempotency key for a program's
// terminal settlement.
func TerminalOccurrenceKey(programID string) string {
	return "program_settled:" + strings.TrimSpace(programID)
}

// PreSpawnRefusalOccurrenceKey returns the canonical idempotency key for a
// pre-spawn refusal before any child execution launched.
func PreSpawnRefusalOccurrenceKey(toolCallID string) string {
	return "pre_spawn_refusal:" + strings.TrimSpace(toolCallID)
}

// recordPreSpawnObjectiveRefusal records a blocked pre-spawn attempt for an
// invocation that bound an objective_id before launch. Never overwrites an
// earlier failed decision on the objective. Returns any storage error so
// callers/replay can converge cleanly.
func (r *ProgramRuntime) recordPreSpawnObjectiveRefusal(
	ctx context.Context,
	binding invocation.ProgramObjectiveBinding,
	source string,
	tc tools.ToolContext,
	refusalCode string,
) error {
	if r == nil || strings.TrimSpace(refusalCode) == "" {
		return nil
	}
	programID := strings.TrimSpace(binding.ProgramID)
	if programID == "" {
		programID = strings.TrimSpace(tc.Identity.ToolCallID)
	}
	occID := PreSpawnRefusalOccurrenceKey(tc.Identity.ToolCallID)
	rev, rootDigest := sourceledger.VerificationState(ctx, tc.Source.Observations, tools.HostWriteRoot(tc))
	decisionStatus := ""
	if binding.RunDisposition == "exact" && r.ProgressStore != nil {
		actual := progress.VerificationArtifact{
			Kind:     binding.Objective.Artifact.Kind,
			Identity: rootDigest,
			Version:  rev,
		}
		obs := progress.VerificationObservation{
			ReceiptID:   tc.Identity.ToolCallID,
			Objective:   binding.Objective,
			Method:      "child_exit",
			Selector:    binding.Objective.Predicate.Selector,
			Executed:    false,
			RefusalCode: refusalCode,
		}
		applied, err := r.ProgressStore.Apply(context.WithoutCancel(ctx), binding.Objective.SessionID, progress.Mutation{}, progress.ApplyOptions{
			CurrentArtifact: actual,
			Observation:     &obs,
		})
		if err != nil {
			return err
		}
		for _, row := range applied.Snapshot.Rows {
			if row.ID == binding.Objective.ItemID && row.Verification != nil {
				decisionStatus = row.Verification.Decision.Status
				break
			}
		}
	}
	if r.Recorder != nil {
		_, err := r.Recorder.RecordVerificationSettlement(context.WithoutCancel(ctx), invocation.VerificationSettlement{
			ProgramID:            programID,
			TerminalOccurrenceID: occID,
			SessionID:            tc.Identity.SessionID,
			RootSessionID:        binding.RootSessionID,
			TurnID:               binding.Objective.TurnID,
			ObjectiveID:          binding.Objective.ItemID,
			ToolCallID:           tc.Identity.ToolCallID,
			ChildReceiptID:       tc.Identity.ToolCallID,
			RunDisposition:       binding.RunDisposition,
			ExecutionState:       "unstarted",
			ObservedVerdict:      "",
			ObjectiveDecision:    decisionStatus,
			SourceRevision:       rev,
			SourceRootDigest:     rootDigest,
			Subject:              screenSettlementText(ctx, binding.Objective.Artifact.Identity),
			RefusalCode:          refusalCode,
			DisplayName:          screenSettlementText(ctx, source),
			SettledAt:            time.Now().UTC(),
		})
		return err
	}
	return nil
}

// settleProgramVerification is the single idempotent terminal publisher for
// immediate, parked, and background program completions. Keyed by
// (program_id, terminal_occurrence_id). Returns any storage error so replay
// converges both progress and settlement stores without divergence.
func (r *ProgramRuntime) settleProgramVerification(
	ctx context.Context,
	run *programRun,
	outcome ProgramOutcome,
) error {
	if r == nil || run == nil || outcome.ProgramID == "" {
		return nil
	}
	binding := run.objectiveBinding
	if binding == nil && r.Recorder != nil {
		loaded, ok, err := r.Recorder.ReadProgramObjective(ctx, run.tc.Identity.SessionID, outcome.ProgramID)
		if err != nil {
			return err
		}
		if ok {
			binding = &loaded
		}
	}
	if binding == nil {
		return nil
	}
	if outcome.Refusal != nil && !outcome.hasAdmittedActivity && outcome.CompletedEffects == 0 && outcome.UncertainEffects == 0 {
		return r.recordPreSpawnObjectiveRefusal(ctx, *binding, run.source, run.tc, outcome.Refusal.Code)
	}
	var sourceRun *tools.SourceRunCapture
	if run.tc.Effects.Out != nil {
		sourceRun = run.tc.Effects.Out.SourceRun
	}
	occID := TerminalOccurrenceKey(outcome.ProgramID)
	detailRef := usableDetailRef(outcome)

	var rev, rootDigest string
	if sourceRun != nil {
		rev, rootDigest = sourceRun.SourceRevision, sourceRun.SourceRootDigest
	}
	exitCode := outcome.Status
	observedVerdict := settlementObservedVerdict(sourceRun, outcome)
	screenedDisplay := screenSettlementText(ctx, run.source)
	screenedSubject := screenSettlementText(ctx, binding.Objective.Artifact.Identity)

	// Related runs NEVER certify the objective.
	if binding.RunDisposition != "exact" {
		if r.Recorder != nil {
			_, err := r.Recorder.RecordVerificationSettlement(context.WithoutCancel(ctx), invocation.VerificationSettlement{
				ProgramID:            outcome.ProgramID,
				TerminalOccurrenceID: occID,
				SessionID:            run.tc.Identity.SessionID,
				RootSessionID:        binding.RootSessionID,
				TurnID:               binding.Objective.TurnID,
				ObjectiveID:          binding.Objective.ItemID,
				ToolCallID:           run.tc.Identity.ToolCallID,
				RunDisposition:       "related",
				ExecutionState:       "executed",
				ObservedVerdict:      observedVerdict,
				ExitCode:             &exitCode,
				SourceRevision:       rev,
				SourceRootDigest:     rootDigest,
				Subject:              screenedSubject,
				DetailRef:            detailRef,
				RefusalCode:          outcomeRefusalCode(outcome),
				DisplayName:          screenedDisplay,
				SettledAt:            time.Now().UTC(),
			})
			return err
		}
		return nil
	}

	// Exact runs: independently verify the actual executed child invocation
	// against the declared checker and selector before constructing the
	// VerificationObservation.
	settlement, err := r.evaluateExactProgramSettlement(ctx, run, *binding, outcome, sourceRun, occID, detailRef, rev, rootDigest, observedVerdict, screenedDisplay, screenedSubject, exitCode)
	if err != nil {
		return err
	}
	if r.Recorder != nil {
		_, err := r.Recorder.RecordVerificationSettlement(context.WithoutCancel(ctx), settlement)
		return err
	}
	return nil
}

func (r *ProgramRuntime) evaluateExactProgramSettlement(
	ctx context.Context,
	run *programRun,
	binding invocation.ProgramObjectiveBinding,
	outcome ProgramOutcome,
	sourceRun *tools.SourceRunCapture,
	occID, detailRef, rev, rootDigest, observedVerdict, screenedDisplay, screenedSubject string,
	exitCode int,
) (invocation.VerificationSettlement, error) {
	o := binding.Objective
	settlement := invocation.VerificationSettlement{
		ProgramID:            outcome.ProgramID,
		TerminalOccurrenceID: occID,
		SessionID:            run.tc.Identity.SessionID,
		RootSessionID:        binding.RootSessionID,
		TurnID:               o.TurnID,
		ObjectiveID:          o.ItemID,
		ToolCallID:           run.tc.Identity.ToolCallID,
		RunDisposition:       "exact",
		ExecutionState:       "executed",
		ObservedVerdict:      observedVerdict,
		ExitCode:             &exitCode,
		SourceRevision:       rev,
		SourceRootDigest:     rootDigest,
		Subject:              screenedSubject,
		DetailRef:            detailRef,
		RefusalCode:          outcomeRefusalCode(outcome),
		DisplayName:          screenedDisplay,
		SettledAt:            time.Now().UTC(),
	}

	// Cross-intent, non-check, or unverifiable runs MUST NEVER mutate the target objective.
	if sourceRun != nil {
		if !sourceRun.IsCheck || (sourceRun.UserIntentID != "" && sourceRun.UserIntentID != o.TurnID) {
			if sourceRun.UserIntentID != "" {
				settlement.TurnID = sourceRun.UserIntentID
			}
			return settlement, nil
		}
		if sourceRun.Verdict == api.SourceVerdictUnverifiable {
			return settlement, nil
		}
	}

	if r.Recorder == nil || r.ProgressStore == nil {
		return settlement, nil
	}
	receipts := r.Recorder.VerificationReceipts()
	childID, err := receipts.MatchingChild(ctx, o.SessionID, outcome.ProgramID, run.source, o.Predicate.Checker)
	if err != nil {
		return settlement, nil
	}
	child, err := receipts.ReadChild(ctx, o.SessionID, o.TurnID, childID)
	if err != nil || child.StartedAt.Before(binding.DeclaredAt) {
		return settlement, nil
	}
	childExit := child.Status
	settlement.ExitCode = &childExit
	settlement.ChildReceiptID = childID

	obs := progress.VerificationObservation{
		ReceiptID: childID,
		Objective: o,
		Selector:  o.Predicate.Selector,
		Method:    "child_exit",
		Observed:  strconv.Itoa(child.Status),
		Executed:  true,
	}
	if o.Predicate.Kind == "suite" {
		obs.Method = "test_suite"
		obs.Observed = ""
		single, scopeErr := receipts.SingleChild(ctx, o.SessionID, outcome.ProgramID)
		if scopeErr == nil && single == childID && !outcome.Truncated && textfile.StringSHA256(run.source) == o.Predicate.Checker && GoJSONChecker(run.source) {
			obs.Count, obs.Observed, obs.Skipped = GoSuiteObservation(outcome.Stdout, o.Predicate.Selector)
		}
	}

	// Fail closed on missing or mismatched source identity: BOTH the captured
	// run revision and the current host-observed revision must be known and
	// match the declared objective artifact to satisfy it.
	currentRev, currentRoot := sourceledger.VerificationState(ctx, run.tc.Source.Observations, tools.HostWriteRoot(run.tc))
	actual := progress.VerificationArtifact{
		Kind:     o.Artifact.Kind,
		Identity: currentRoot,
		Version:  currentRev,
	}
	if rev == "" || rootDigest == "" || rev != o.Artifact.Version || rootDigest != o.Artifact.Identity {
		actual.Version, actual.Identity = rev, rootDigest
	}

	decision := o.Evaluate(actual, obs)
	satisfied := decision.Status == "verified"
	settlement.AssertionSatisfied = &satisfied
	if o.Predicate.Kind == "suite" && !satisfied && childExit == 0 && (decision.Reason == "no_tests_executed" || decision.Reason == "assertion_not_executed") {
		settlement.ObservedVerdict = "unverifiable"
	} else if decision.Status == "skipped" {
		settlement.ObservedVerdict = "skipped"
	}
	applied, applyErr := r.ProgressStore.Apply(context.WithoutCancel(ctx), o.SessionID, progress.Mutation{}, progress.ApplyOptions{
		CurrentArtifact: actual,
		Observation:     &obs,
	})
	if applyErr != nil {
		return settlement, applyErr
	}
	for _, row := range applied.Snapshot.Rows {
		if row.ID == o.ItemID && row.Verification != nil {
			settlement.ObjectiveDecision = row.Verification.Decision.Status
			break
		}
	}
	return settlement, nil
}

func settlementObservedVerdict(sourceRun *tools.SourceRunCapture, outcome ProgramOutcome) string {
	if sourceRun != nil {
		switch sourceRun.Verdict {
		case api.SourceVerdictPassed:
			return "passed"
		case api.SourceVerdictFailed:
			return "failed"
		case api.SourceVerdictUnverifiable:
			return "unverifiable"
		}
	}
	if outcome.Refusal != nil || outcome.State == "interrupted" || outcome.State == "rejected" {
		return "unverifiable"
	}
	if outcome.Status == 0 && len(outcome.NonzeroExecutions) == 0 {
		return "passed"
	}
	return "failed"
}

func outcomeRefusalCode(outcome ProgramOutcome) string {
	if outcome.Refusal != nil {
		return strings.TrimSpace(outcome.Refusal.Code)
	}
	return ""
}

func usableDetailRef(outcome ProgramOutcome) string {
	if ref := strings.TrimSpace(outcome.StdoutRef); ref != "" {
		return ref
	}
	if ref := strings.TrimSpace(outcome.StderrRef); ref != "" {
		return ref
	}
	return strings.TrimSpace(outcome.DetailRef)
}
