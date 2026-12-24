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
	return runeclamp.ClampBytes(strings.TrimSpace(out), 240)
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
			return s.RecordPreSpawnRefusal(settleCtx, *binding, tc, outcome.RefusalCode)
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
		ExitCode:        &outcome.Status,
		DetailRef:       usableDetailRef(outcome),
		RefusalCode:     outcome.RefusalCode,
	}
	if sourceRun != nil {
		end.SourceRevision, end.SourceRootDigest = sourceRun.SourceRevision, sourceRun.SourceRootDigest
		if sourceRun.UserIntentID != "" && sourceRun.UserIntentID != binding.Objective.TurnID {
			end.TurnID = sourceRun.UserIntentID
		}
	}
	observation, exitCode, err := s.observeExact(settleCtx, *binding, source, outcome, sourceRun)
	if err != nil {
		return err
	}
	if observation == nil {
		return bindings.EndRun(settleCtx, *binding, end)
	}
	end.ExitCode = &exitCode
	return s.recordExact(settleCtx, tc, *observation, end)
}

// observeExact returns what the run observed of the exact check it was started
// for and the checker's exit status, or nil when nothing the run did can decide
// that check.
func (s Settler) observeExact(
	ctx context.Context,
	binding invocation.ProgramObjectiveBinding,
	source string,
	outcome TerminalOutcome,
	sourceRun *tools.SourceRunCapture,
) (observed *progress.VerificationObservation, exitCode int, err error) {
	o := binding.Objective
	if binding.RunDisposition != api.VerificationRunDispositionExact || s.Recorder == nil || s.ProgressStore == nil {
		return nil, 0, nil
	}
	if sourceRun != nil && (!sourceRun.IsCheck || sourceRun.Verdict == api.SourceVerdictUnverifiable ||
		(sourceRun.UserIntentID != "" && sourceRun.UserIntentID != o.TurnID)) {
		return nil, 0, nil
	}
	receipts := s.Recorder.VerificationReceipts()
	childID, err := receipts.MatchingChild(ctx, o.SessionID, outcome.ProgramID, source, o.Predicate.Checker)
	if errors.Is(err, invocation.ErrVerificationChildNotFound) || errors.Is(err, invocation.ErrVerificationChildAmbiguous) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	child, err := receipts.ReadChild(ctx, o.SessionID, o.TurnID, childID)
	if errors.Is(err, sql.ErrNoRows) || errors.Is(err, invocation.ErrVerificationChildNoStatus) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	if child.StartedAt.Before(binding.DeclaredAt) {
		return nil, 0, nil
	}
	obs := &progress.VerificationObservation{
		CheckID:   binding.CheckID,
		ReceiptID: childID,
		Objective: o,
		Selector:  o.Predicate.Selector,
		Method:    progress.VerificationMethodChildExit,
		Observed:  strconv.Itoa(child.Status),
		Executed:  true,
	}
	if o.Predicate.Kind == progress.VerificationPredicateSuite {
		obs.Method, obs.Observed = progress.VerificationMethodTestSuite, ""
		single, scopeErr := receipts.SingleChild(ctx, o.SessionID, outcome.ProgramID)
		if scopeErr == nil && single == childID && !outcome.Truncated && textfile.StringSHA256(source) == o.Predicate.Checker && GoJSONChecker(source) {
			obs.Count, obs.Observed, obs.Skipped = GoSuiteObservation(outcome.Stdout, o.Predicate.Selector)
		}
	}
	return obs, child.Status, nil
}

// recordExact records the end of a run with what it observed, and the decision
// that makes.
func (s Settler) recordExact(ctx context.Context, tc tools.ToolContext, obs progress.VerificationObservation, end progress.RunEnd) error {
	o := obs.Objective
	// Fail closed on missing or mismatched source identity.
	ran := progress.VerificationArtifact{Kind: o.Artifact.Kind, Identity: end.SourceRootDigest, Version: end.SourceRevision}
	if ran == o.Artifact {
		ran.Version, ran.Identity = sourceledger.VerificationState(ctx, tc.Source.Observations, tools.HostWriteRoot(tc))
	}
	if o.Predicate.Kind == progress.VerificationPredicateSuite {
		switch decision := o.Evaluate(ran, obs); {
		case decision.Status == api.VerificationDecisionSkipped:
			end.ObservedVerdict = api.VerificationObservedVerdictSkipped
		case *end.ExitCode == 0 && (decision.Reason == "no_tests_executed" || decision.Reason == "assertion_not_executed"):
			end.ObservedVerdict = api.VerificationObservedVerdictUnverifiable
		}
	}
	_, err := s.ProgressStore.Apply(ctx, o.SessionID, progress.Mutation{}, progress.ApplyOptions{
		CurrentArtifact: ran,
		Observation:     &obs,
		Run:             &end,
	})
	return err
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
