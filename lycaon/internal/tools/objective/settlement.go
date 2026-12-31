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
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// Settler evaluates and durably settles objective-bound programs through a
// single idempotent publisher.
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
	StdoutRef           string
	StderrRef           string
	DetailRef           string
	HasAdmittedActivity bool
	CompletedEffects    int
	UncertainEffects    int
	NonzeroCount        int
	RefusalCode         string
	Check               CheckRuns
}

// CheckRuns is what the checks that answer the objective found together.
type CheckRuns struct {
	Status  int
	Verdict string
	// Related reports that the runs decide nothing about the objective.
	Related bool
	// Exact are the runs of the declared checker, every one of which must meet
	// the objective.
	Exact []ExactRun
}

// ExactRun is one run of the declared checker.
type ExactRun struct {
	// ExecutionID is the recorded execution whose status is the check's.
	ExecutionID string
	// Suite read the run's output when it is the declared test runner's.
	Suite *SuiteStream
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
			DisplayName:          binding.DisplayName,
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
	tc tools.ToolContext,
	err error,
) error {
	if binding == nil || err == nil {
		return err
	}
	if reject := toolrejection.AsToolReject(err); reject != nil {
		if refErr := s.RecordPreSpawnRefusal(ctx, *binding, tc, reject.Code.String()); refErr != nil {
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
	tc tools.ToolContext,
	outcome TerminalOutcome,
) (api.VerificationDecision, error) {
	if outcome.ProgramID == "" {
		return "", nil
	}
	settleCtx := context.WithoutCancel(ctx)
	bindings := s.Recorder.VerificationBindings()
	if binding == nil && bindings != nil {
		loaded, ok, err := bindings.ReadProgramObjective(settleCtx, tc.Identity.SessionID, outcome.ProgramID)
		if err != nil {
			return "", err
		}
		if ok {
			binding = &loaded
		}
	}
	if binding == nil {
		return "", nil
	}
	if outcome.RefusalCode != "" && outcome.CompletedEffects == 0 {
		var hasExecutedChild bool
		if bindings != nil {
			var err error
			hasExecutedChild, err = bindings.HasProgramExecutions(settleCtx, outcome.ProgramID)
			if err != nil {
				return "", err
			}
		} else {
			hasExecutedChild = outcome.UncertainEffects > 0
		}
		if !hasExecutedChild {
			return "", s.RecordPreSpawnRefusal(settleCtx, *binding, tc, outcome.RefusalCode)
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
	exitCode := outcome.Check.Status
	observedVerdict := settlementObservedVerdict(sourceRun, outcome)
	screenedSubject := ScreenDisplayText(settleCtx, binding.Objective.Artifact.Identity)

	// Related runs NEVER certify the objective.
	if binding.RunDisposition != api.VerificationRunDispositionExact || outcome.Check.Related {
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
				DisplayName:          binding.DisplayName,
				SettledAt:            time.Now().UTC(),
			})
			return "", err
		}
		return "", nil
	}

	settlement, err := s.evaluateExact(settleCtx, *binding, tc.Identity, outcome, sourceRun, occID, detailRef, rev, rootDigest, observedVerdict, screenedSubject, exitCode)
	if err != nil {
		return "", err
	}
	if bindings != nil {
		if _, err := bindings.RecordVerificationSettlement(settleCtx, settlement); err != nil {
			return "", err
		}
	}
	return settlement.ObjectiveDecision, nil
}

func (s Settler) evaluateExact(
	ctx context.Context,
	binding invocation.ProgramObjectiveBinding,
	call tools.InvocationIdentity,
	outcome TerminalOutcome,
	sourceRun *tools.SourceRunCapture,
	occID, detailRef, rev, rootDigest string,
	observedVerdict api.VerificationObservedVerdict,
	screenedSubject string,
	exitCode int,
) (invocation.VerificationSettlement, error) {
	o := binding.Objective
	settlement := invocation.VerificationSettlement{
		ProgramID:            outcome.ProgramID,
		TerminalOccurrenceID: occID,
		SessionID:            call.SessionID,
		RootSessionID:        binding.RootSessionID,
		TurnID:               o.TurnID,
		ObjectiveID:          o.ItemID,
		ToolCallID:           call.ToolCallID,
		RunDisposition:       api.VerificationRunDispositionExact,
		ExecutionState:       api.VerificationExecutionStateExecuted,
		ObservedVerdict:      observedVerdict,
		ExitCode:             &exitCode,
		SourceRevision:       rev,
		SourceRootDigest:     rootDigest,
		Subject:              screenedSubject,
		DetailRef:            detailRef,
		RefusalCode:          outcome.RefusalCode,
		DisplayName:          binding.DisplayName,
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
		if observedVerdict == api.VerificationObservedVerdictUnverifiable {
			return settlement, nil
		}
	}

	if s.Recorder == nil || s.ProgressStore == nil {
		return settlement, nil
	}
	// The version the runs were read on, which later writes do not change.
	actual := progress.VerificationArtifact{Kind: o.Artifact.Kind, Identity: rootDigest, Version: rev}
	obs, childExit, err := s.observeExact(ctx, binding, actual, outcome.Check.Exact)
	if err != nil || obs == nil {
		return settlement, err
	}
	settlement.ExitCode, settlement.ChildReceiptID = &childExit, obs.ReceiptID

	decision := o.Evaluate(actual, *obs)
	satisfied := decision.Status == api.VerificationDecisionVerified
	settlement.AssertionSatisfied = &satisfied
	if o.Predicate.Kind == "suite" && !satisfied && childExit == 0 && (decision.Reason == "no_tests_executed" || decision.Reason == "assertion_not_executed") {
		settlement.ObservedVerdict = api.VerificationObservedVerdictUnverifiable
	} else if decision.Status == api.VerificationDecisionSkipped {
		settlement.ObservedVerdict = api.VerificationObservedVerdictSkipped
	}
	applied, applyErr := s.ProgressStore.Apply(ctx, o.SessionID, progress.Mutation{}, progress.ApplyOptions{
		CurrentArtifact: actual,
		Observation:     obs,
	})
	if applyErr != nil {
		return settlement, applyErr
	}
	settlement.ObjectiveDecision = attemptDecisionStatus(applied.Snapshot.Rows, o.ItemID, obs.ReceiptID)
	return settlement, nil
}

// observeExact is the observation that decides the objective: the first run
// that does not meet it, or else the last. It is nil when a run left no
// receipt that can decide anything.
func (s Settler) observeExact(ctx context.Context, binding invocation.ProgramObjectiveBinding, actual progress.VerificationArtifact, runs []ExactRun) (decides *progress.VerificationObservation, exit int, err error) {
	o := binding.Objective
	receipts := s.Recorder.VerificationReceipts()
	for _, run := range runs {
		child, err := receipts.ReadChild(ctx, o.SessionID, o.TurnID, run.ExecutionID)
		if errors.Is(err, sql.ErrNoRows) || errors.Is(err, invocation.ErrVerificationChildNoStatus) {
			return nil, 0, nil
		}
		if err != nil {
			return nil, 0, err
		}
		if child.StartedAt.Before(binding.DeclaredAt) {
			return nil, 0, nil
		}
		decides, exit = &progress.VerificationObservation{
			ReceiptID: run.ExecutionID,
			Objective: o,
			Selector:  o.Predicate.Selector,
			Method:    progress.VerificationMethodChildExit,
			Observed:  strconv.Itoa(child.Status),
			Executed:  true,
		}, child.Status
		if o.Predicate.Kind == progress.VerificationPredicateSuite {
			decides.Method, decides.Observed = progress.VerificationMethodTestSuite, ""
			if run.Suite != nil {
				decides.Count, decides.Observed, decides.Skipped = run.Suite.Observation()
			}
		}
		if o.Evaluate(actual, *decides).Status != api.VerificationDecisionVerified {
			break
		}
	}
	return decides, exit, nil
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

// settlementObservedVerdict is the check's own verdict. A run whose source is
// unknown, or that the host ended, observed no verdict but a failure.
func settlementObservedVerdict(sourceRun *tools.SourceRunCapture, outcome TerminalOutcome) api.VerificationObservedVerdict {
	unverifiable := outcome.RefusalCode != "" || outcome.State == "interrupted" || outcome.State == "rejected" ||
		sourceRun != nil && sourceRun.Verdict == api.SourceVerdictUnverifiable
	switch {
	case outcome.Check.Verdict == api.SourceVerdictFailed && (sourceRun == nil || sourceRun.Verdict == api.SourceVerdictFailed):
		return api.VerificationObservedVerdictFailed
	case outcome.Check.Verdict == api.SourceVerdictPassed && !unverifiable:
		return api.VerificationObservedVerdictPassed
	}
	return api.VerificationObservedVerdictUnverifiable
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
