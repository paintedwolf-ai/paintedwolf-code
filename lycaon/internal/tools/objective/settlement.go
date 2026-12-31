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
	rev, rootDigest := sourceledger.VerificationState(settleCtx, tc.Source.Observations, tools.HostWriteRoot(tc))
	end := progress.RunEnd{
		Start:            binding.RunStart(),
		ExecutionState:   api.VerificationExecutionStateUnstarted,
		SourceRevision:   rev,
		SourceRootDigest: rootDigest,
		RefusalCode:      refusalCode,
	}
	if binding.RunDisposition != api.VerificationRunDispositionExact || s.ProgressStore == nil {
		return s.Recorder.VerificationBindings().EndRun(settleCtx, binding, end)
	}
	_, err := s.ProgressStore.Apply(settleCtx, binding.Objective.SessionID, progress.Mutation{}, progress.ApplyOptions{
		CurrentArtifact: progress.VerificationArtifact{Kind: binding.Objective.Artifact.Kind, Identity: rootDigest, Version: rev},
		Observation: &progress.VerificationObservation{
			CheckID:     binding.CheckID,
			ReceiptID:   tc.Identity.ToolCallID,
			Objective:   binding.Objective,
			Method:      progress.VerificationMethodChildExit,
			Selector:    binding.Objective.Predicate.Selector,
			RefusalCode: refusalCode,
		},
		Run: &end,
	})
	return err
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
	end := progress.RunEnd{
		Start:           binding.RunStart(),
		ExecutionState:  api.VerificationExecutionStateExecuted,
		ObservedVerdict: settlementObservedVerdict(sourceRun, outcome),
		ExitCode:        &outcome.Check.Status,
		DetailRef:       usableDetailRef(outcome),
		RefusalCode:     outcome.RefusalCode,
	}
	if sourceRun != nil {
		end.SourceRevision, end.SourceRootDigest = sourceRun.SourceRevision, sourceRun.SourceRootDigest
		if sourceRun.UserIntentID != "" && sourceRun.UserIntentID != binding.Objective.TurnID {
			end.TurnID = sourceRun.UserIntentID
		}
	}
	if outcome.Check.Related && binding.RunDisposition == api.VerificationRunDispositionExact {
		end.Disposition = api.VerificationRunDispositionRelated
	}
	// The version the runs were read on, which later writes do not change.
	ran := progress.VerificationArtifact{Kind: binding.Objective.Artifact.Kind, Identity: end.SourceRootDigest, Version: end.SourceRevision}
	observation, exitCode, err := s.observeExact(settleCtx, *binding, ran, outcome, sourceRun)
	if err != nil {
		return "", err
	}
	if observation == nil {
		return "", bindings.EndRun(settleCtx, *binding, end)
	}
	end.ExitCode = &exitCode
	return s.recordExact(settleCtx, ran, *observation, end)
}

// observeExact returns the observation that decides the exact check the program
// was started for, and the checker's exit status: the first run of the check
// that does not meet it, or else the last. It is nil when nothing the program
// did can decide that check.
func (s Settler) observeExact(
	ctx context.Context,
	binding invocation.ProgramObjectiveBinding,
	ran progress.VerificationArtifact,
	outcome TerminalOutcome,
	sourceRun *tools.SourceRunCapture,
) (observed *progress.VerificationObservation, exitCode int, err error) {
	o := binding.Objective
	if binding.RunDisposition != api.VerificationRunDispositionExact || outcome.Check.Related || s.Recorder == nil || s.ProgressStore == nil {
		return nil, 0, nil
	}
	if sourceRun != nil && (!sourceRun.IsCheck ||
		settlementObservedVerdict(sourceRun, outcome) == api.VerificationObservedVerdictUnverifiable ||
		(sourceRun.UserIntentID != "" && sourceRun.UserIntentID != o.TurnID)) {
		return nil, 0, nil
	}
	receipts := s.Recorder.VerificationReceipts()
	for _, run := range outcome.Check.Exact {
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
		observed, exitCode = &progress.VerificationObservation{
			CheckID:   binding.CheckID,
			ReceiptID: run.ExecutionID,
			Objective: o,
			Selector:  o.Predicate.Selector,
			Method:    progress.VerificationMethodChildExit,
			Observed:  strconv.Itoa(child.Status),
			Executed:  true,
		}, child.Status
		if o.Predicate.Kind == progress.VerificationPredicateSuite {
			observed.Method, observed.Observed = progress.VerificationMethodTestSuite, ""
			if run.Suite != nil {
				observed.Count, observed.Observed, observed.Skipped = run.Suite.Observation()
			}
		}
		if o.Evaluate(ran, *observed).Status != api.VerificationDecisionVerified {
			break
		}
	}
	return observed, exitCode, nil
}

// recordExact records the end of a run with what it observed, and the decision
// that makes when it is the one in force.
func (s Settler) recordExact(ctx context.Context, ran progress.VerificationArtifact, obs progress.VerificationObservation, end progress.RunEnd) (api.VerificationDecision, error) {
	o := obs.Objective
	if o.Predicate.Kind == progress.VerificationPredicateSuite {
		switch decision := o.Evaluate(ran, obs); {
		case decision.Status == api.VerificationDecisionSkipped:
			end.ObservedVerdict = api.VerificationObservedVerdictSkipped
		case *end.ExitCode == 0 && (decision.Reason == "no_tests_executed" || decision.Reason == "assertion_not_executed"):
			end.ObservedVerdict = api.VerificationObservedVerdictUnverifiable
		}
	}
	applied, err := s.ProgressStore.Apply(ctx, o.SessionID, progress.Mutation{}, progress.ApplyOptions{
		CurrentArtifact: ran,
		Observation:     &obs,
		Run:             &end,
	})
	if err != nil {
		return "", err
	}
	// A decision that an earlier run made is not this run's.
	if decision := applied.ObservedCheck.Record.Decision; decision.ReceiptID == obs.ReceiptID {
		return decision.Status, nil
	}
	return "", nil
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
