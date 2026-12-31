package objective

import (
	"context"
	"database/sql"
	"errors"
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
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// Settler evaluates and durably settles objective-bound command and verify
// programs through a single idempotent publisher.
type Settler struct {
	Recorder      *invocation.SQLRecorder
	ProgressStore progress.Store
}

// TerminalOutcome carries the settled program facts needed to evaluate and
// record a verification settlement without coupling to command.ProgramOutcome.
type TerminalOutcome struct {
	ProgramID           string
	State               string
	Status              int
	Stdout              string
	StdoutRef           string
	StderrRef           string
	DetailRef           string
	Truncated           bool
	HasAdmittedActivity bool
	CompletedEffects    int
	UncertainEffects    int
	NonzeroCount        int
	RefusalCode         string
}

var settlementSecretMatcher = sync.OnceValues(secretmatch.BuildMatcher)

// ScreenDisplayText redacts URL credentials and catalog secret patterns before
// any verification display name or subject is persisted.
func ScreenDisplayText(ctx context.Context, text string) string {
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
	return runeclamp.FitBytes(strings.TrimSpace(out), 240)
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

// RecordPreSpawnRefusal records a blocked pre-spawn attempt for an invocation
// that bound an objective_id before launch. Never overwrites an earlier failed
// decision on the objective. Uses a detached context so durable settlement
// survives caller cancellation.
func (s Settler) RecordPreSpawnRefusal(
	ctx context.Context,
	binding invocation.ProgramObjectiveBinding,
	source string,
	tc tools.ToolContext,
	refusalCode string,
) error {
	if strings.TrimSpace(refusalCode) == "" {
		return nil
	}
	settleCtx := context.WithoutCancel(ctx)
	programID := strings.TrimSpace(binding.ProgramID)
	if programID == "" {
		programID = strings.TrimSpace(tc.Identity.ToolCallID)
	}
	occID := PreSpawnRefusalOccurrenceKey(tc.Identity.ToolCallID)
	rev, rootDigest := sourceledger.VerificationState(settleCtx, tc.Source.Observations, tools.HostWriteRoot(tc))
	var decisionStatus api.VerificationDecision
	if binding.RunDisposition == api.VerificationRunDispositionExact && s.ProgressStore != nil {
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
		applied, err := s.ProgressStore.Apply(settleCtx, binding.Objective.SessionID, progress.Mutation{}, progress.ApplyOptions{
			CurrentArtifact: actual,
			Observation:     &obs,
		})
		if err != nil {
			return err
		}
		decisionStatus = attemptDecisionStatus(applied.Snapshot.Rows, binding.Objective.ItemID, obs.ReceiptID)
	}
	if bindings := s.Recorder.VerificationBindings(); bindings != nil {
		_, err := bindings.RecordVerificationSettlement(settleCtx, invocation.VerificationSettlement{
			ProgramID:            programID,
			TerminalOccurrenceID: occID,
			SessionID:            tc.Identity.SessionID,
			RootSessionID:        binding.RootSessionID,
			TurnID:               binding.Objective.TurnID,
			ObjectiveID:          binding.Objective.ItemID,
			ToolCallID:           tc.Identity.ToolCallID,
			ChildReceiptID:       tc.Identity.ToolCallID,
			RunDisposition:       binding.RunDisposition,
			ExecutionState:       api.VerificationExecutionStateUnstarted,
			ObjectiveDecision:    decisionStatus,
			SourceRevision:       rev,
			SourceRootDigest:     rootDigest,
			Subject:              ScreenDisplayText(settleCtx, binding.Objective.Artifact.Identity),
			RefusalCode:          refusalCode,
			DisplayName:          ScreenDisplayText(settleCtx, source),
			SettledAt:            time.Now().UTC(),
		})
		return err
	}
	return nil
}

// RecordBinding persists an admitted objective binding if present.
func (s Settler) RecordBinding(ctx context.Context, binding *invocation.ProgramObjectiveBinding) error {
	if binding == nil {
		return nil
	}
	if store := s.Recorder.VerificationBindings(); store != nil {
		return store.RecordProgramObjective(ctx, *binding)
	}
	return nil
}

// RecordToolReject records a pre-spawn refusal when binding is non-nil and
// err is a host tool rejection, joining any persistence error onto err.
func (s Settler) RecordToolReject(
	ctx context.Context,
	binding *invocation.ProgramObjectiveBinding,
	source string,
	tc tools.ToolContext,
	err error,
) error {
	if binding == nil || err == nil {
		return err
	}
	if reject := toolrejection.AsToolReject(err); reject != nil {
		if refErr := s.RecordPreSpawnRefusal(ctx, *binding, source, tc, reject.Code.String()); refErr != nil {
			return errors.Join(err, refErr)
		}
	}
	return err
}

// SettleProgram is the single idempotent terminal publisher for immediate,
// parked, and background program completions. Uses context.WithoutCancel so
// durable settlement survives caller cancellation cleanly.
func (s Settler) SettleProgram(
	ctx context.Context,
	binding *invocation.ProgramObjectiveBinding,
	source string,
	tc tools.ToolContext,
	outcome TerminalOutcome,
) error {
	if outcome.ProgramID == "" {
		return nil
	}
	settleCtx := context.WithoutCancel(ctx)
	bindings := s.Recorder.VerificationBindings()
	if binding == nil && bindings != nil {
		loaded, ok, err := bindings.ReadProgramObjective(settleCtx, tc.Identity.SessionID, outcome.ProgramID)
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
	if outcome.RefusalCode != "" && outcome.CompletedEffects == 0 {
		var hasExecutedChild bool
		if bindings != nil {
			var err error
			hasExecutedChild, err = bindings.HasProgramExecutions(settleCtx, outcome.ProgramID)
			if err != nil {
				return err
			}
		} else {
			hasExecutedChild = outcome.UncertainEffects > 0
		}
		if !hasExecutedChild {
			return s.RecordPreSpawnRefusal(settleCtx, *binding, source, tc, outcome.RefusalCode)
		}
	}
	var sourceRun *tools.SourceRunCapture
	if tc.Effects.Out != nil {
		sourceRun = tc.Effects.Out.SourceRun
	}
	occID := TerminalOccurrenceKey(outcome.ProgramID)
	detailRef := usableDetailRef(outcome)

	var rev, rootDigest string
	if sourceRun != nil {
		rev, rootDigest = sourceRun.SourceRevision, sourceRun.SourceRootDigest
	}
	exitCode := outcome.Status
	observedVerdict := settlementObservedVerdict(sourceRun, outcome)
	screenedDisplay := ScreenDisplayText(settleCtx, source)
	screenedSubject := ScreenDisplayText(settleCtx, binding.Objective.Artifact.Identity)

	// Related runs NEVER certify the objective.
	if binding.RunDisposition != api.VerificationRunDispositionExact {
		if bindings != nil {
			_, err := bindings.RecordVerificationSettlement(settleCtx, invocation.VerificationSettlement{
				ProgramID:            outcome.ProgramID,
				TerminalOccurrenceID: occID,
				SessionID:            tc.Identity.SessionID,
				RootSessionID:        binding.RootSessionID,
				TurnID:               binding.Objective.TurnID,
				ObjectiveID:          binding.Objective.ItemID,
				ToolCallID:           tc.Identity.ToolCallID,
				RunDisposition:       api.VerificationRunDispositionRelated,
				ExecutionState:       api.VerificationExecutionStateExecuted,
				ObservedVerdict:      observedVerdict,
				ExitCode:             &exitCode,
				SourceRevision:       rev,
				SourceRootDigest:     rootDigest,
				Subject:              screenedSubject,
				DetailRef:            detailRef,
				RefusalCode:          outcome.RefusalCode,
				DisplayName:          screenedDisplay,
				SettledAt:            time.Now().UTC(),
			})
			return err
		}
		return nil
	}

	settlement, err := s.evaluateExact(settleCtx, *binding, source, tc, outcome, sourceRun, occID, detailRef, rev, rootDigest, observedVerdict, screenedDisplay, screenedSubject, exitCode)
	if err != nil {
		return err
	}
	if bindings != nil {
		_, err := bindings.RecordVerificationSettlement(settleCtx, settlement)
		return err
	}
	return nil
}

func (s Settler) evaluateExact(
	ctx context.Context,
	binding invocation.ProgramObjectiveBinding,
	source string,
	tc tools.ToolContext,
	outcome TerminalOutcome,
	sourceRun *tools.SourceRunCapture,
	occID, detailRef, rev, rootDigest string,
	observedVerdict api.VerificationObservedVerdict,
	screenedDisplay, screenedSubject string,
	exitCode int,
) (invocation.VerificationSettlement, error) {
	o := binding.Objective
	settlement := invocation.VerificationSettlement{
		ProgramID:            outcome.ProgramID,
		TerminalOccurrenceID: occID,
		SessionID:            tc.Identity.SessionID,
		RootSessionID:        binding.RootSessionID,
		TurnID:               o.TurnID,
		ObjectiveID:          o.ItemID,
		ToolCallID:           tc.Identity.ToolCallID,
		RunDisposition:       api.VerificationRunDispositionExact,
		ExecutionState:       api.VerificationExecutionStateExecuted,
		ObservedVerdict:      observedVerdict,
		ExitCode:             &exitCode,
		SourceRevision:       rev,
		SourceRootDigest:     rootDigest,
		Subject:              screenedSubject,
		DetailRef:            detailRef,
		RefusalCode:          outcome.RefusalCode,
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

	if s.Recorder == nil || s.ProgressStore == nil {
		return settlement, nil
	}
	receipts := s.Recorder.VerificationReceipts()
	childID, err := receipts.MatchingChild(ctx, o.SessionID, outcome.ProgramID, source, o.Predicate.Checker)
	if err != nil {
		if errors.Is(err, invocation.ErrVerificationChildNotFound) || errors.Is(err, invocation.ErrVerificationChildAmbiguous) {
			return settlement, nil
		}
		return settlement, err
	}
	child, err := receipts.ReadChild(ctx, o.SessionID, o.TurnID, childID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) || errors.Is(err, invocation.ErrVerificationChildNoStatus) {
			return settlement, nil
		}
		return settlement, err
	}
	if child.StartedAt.Before(binding.DeclaredAt) {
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
		if scopeErr == nil && single == childID && !outcome.Truncated && textfile.StringSHA256(source) == o.Predicate.Checker && GoJSONChecker(source) {
			obs.Count, obs.Observed, obs.Skipped = GoSuiteObservation(outcome.Stdout, o.Predicate.Selector)
		}
	}

	// Fail closed on missing or mismatched source identity.
	currentRev, currentRoot := sourceledger.VerificationState(ctx, tc.Source.Observations, tools.HostWriteRoot(tc))
	actual := progress.VerificationArtifact{
		Kind:     o.Artifact.Kind,
		Identity: currentRoot,
		Version:  currentRev,
	}
	if rev == "" || rootDigest == "" || rev != o.Artifact.Version || rootDigest != o.Artifact.Identity {
		actual.Version, actual.Identity = rev, rootDigest
	}

	decision := o.Evaluate(actual, obs)
	satisfied := decision.Status == api.VerificationDecisionVerified
	settlement.AssertionSatisfied = &satisfied
	if o.Predicate.Kind == "suite" && !satisfied && childExit == 0 && (decision.Reason == "no_tests_executed" || decision.Reason == "assertion_not_executed") {
		settlement.ObservedVerdict = api.VerificationObservedVerdictUnverifiable
	} else if decision.Status == api.VerificationDecisionSkipped {
		settlement.ObservedVerdict = api.VerificationObservedVerdictSkipped
	}
	applied, applyErr := s.ProgressStore.Apply(ctx, o.SessionID, progress.Mutation{}, progress.ApplyOptions{
		CurrentArtifact: actual,
		Observation:     &obs,
	})
	if applyErr != nil {
		return settlement, applyErr
	}
	settlement.ObjectiveDecision = attemptDecisionStatus(applied.Snapshot.Rows, o.ItemID, obs.ReceiptID)
	return settlement, nil
}

// attemptDecisionStatus returns the objective decision only when it was recorded
// for this attempt's receipt, avoiding copying an earlier attempt's status.
func attemptDecisionStatus(rows []progress.Row, itemID, receiptID string) api.VerificationDecision {
	if receiptID == "" {
		return ""
	}
	for _, row := range rows {
		if row.ID == itemID && row.Verification != nil && row.Verification.Decision.ReceiptID == receiptID {
			return row.Verification.Decision.Status
		}
	}
	return ""
}

func settlementObservedVerdict(sourceRun *tools.SourceRunCapture, outcome TerminalOutcome) api.VerificationObservedVerdict {
	if sourceRun != nil {
		switch sourceRun.Verdict {
		case api.SourceVerdictPassed:
			return api.VerificationObservedVerdictPassed
		case api.SourceVerdictFailed:
			return api.VerificationObservedVerdictFailed
		case api.SourceVerdictUnverifiable:
			return api.VerificationObservedVerdictUnverifiable
		}
	}
	if outcome.RefusalCode != "" || outcome.State == "interrupted" || outcome.State == "rejected" {
		return api.VerificationObservedVerdictUnverifiable
	}
	if outcome.Status == 0 && outcome.NonzeroCount == 0 {
		return api.VerificationObservedVerdictPassed
	}
	return api.VerificationObservedVerdictFailed
}

func usableDetailRef(outcome TerminalOutcome) string {
	if ref := strings.TrimSpace(outcome.StdoutRef); ref != "" {
		return ref
	}
	if ref := strings.TrimSpace(outcome.StderrRef); ref != "" {
		return ref
	}
	return strings.TrimSpace(outcome.DetailRef)
}
