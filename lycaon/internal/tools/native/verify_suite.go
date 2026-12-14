package native

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/objective"
	"github.com/lycaon/lycaon/pkg/literaljson"
	"maps"
	"strconv"
	"time"
)

// runObjectiveChecker uses the existing program runtime and its source capture.
// A suite requires a terminal record for the declared Go package or package::test.
func (t *VerifyTool) runObjectiveChecker(ctx context.Context, tc tools.ToolContext, o progress.VerificationObjective, declared time.Time, args map[string]any, source string) (string, error) {
	if o.Artifact.Kind != "source_tree" || t.Programs == nil || t.ChildReceipt == nil || t.SingleChild == nil || t.MatchingChild == nil || tc.Effects.Out == nil {
		return "", fmt.Errorf("verification requires the declared source tree and checker")
	}
	program := maps.Clone(args)
	if t.Programs.ProgressStore == nil {
		delete(program, "objective_id")
	}
	if t.DeclaredCommand != nil {
		if err := rejectDeclaredCommandOverride(t.DeclaredCommand(tc.ActiveRootPath()), program); err != nil {
			return "", err
		}
	}
	tc.Execution.VerificationCheck = true
	raw, err := t.Programs.Run(ctx, "verify", program, tc)
	if err != nil {
		return raw, err
	}
	run := tc.Effects.Out.SourceRun
	if run == nil {
		return raw, nil
	} // A parked program has not produced a terminal check.
	if run.Verdict == "unverifiable" || run.SourceRevision != o.Artifact.Version || run.SourceRootDigest != o.Artifact.Identity || !run.IsCheck || run.UserIntentID != o.TurnID {
		return raw, nil
	}
	var outcome command.ProgramOutcome
	if err := json.Unmarshal([]byte(raw), &outcome); err != nil {
		return "", err
	}
	if outcome.ProgramID != run.ProgramID || outcome.ProgramID == "" {
		return raw, nil
	}
	if t.Programs.ProgressStore != nil {
		// ProgramRuntime.Run is the single settlement authority across immediate,
		// parked, and background completions. Return the settled VerificationRecord
		// only when this program's own matching child receipt was recorded.
		childID, matchErr := t.MatchingChild(ctx, o.SessionID, outcome.ProgramID, source, o.Predicate.Checker)
		if matchErr == nil && childID != "" {
			if snap, snapErr := t.Progress.Snapshot(ctx, o.SessionID); snapErr == nil {
				for _, row := range snap.Rows {
					if row.ID == o.ItemID && row.Verification != nil && verificationHasReceipt(row.Verification, childID) {
						encoded, encErr := literaljson.Marshal(row.Verification)
						return string(encoded), encErr
					}
				}
			}
		}
		return raw, nil
	}
	if id, err := t.MatchingChild(ctx, o.SessionID, outcome.ProgramID, source, o.Predicate.Checker); err == nil {
		return t.publishCheckerVerification(ctx, tc, o, declared, outcome, source, id)
	}
	// The command still ran, but no scoped evidence can be attributed to the checker.
	return raw, nil
}

func (t *VerifyTool) publishCheckerVerification(ctx context.Context, tc tools.ToolContext, o progress.VerificationObjective, declared time.Time, outcome command.ProgramOutcome, source, id string) (string, error) {
	child, err := t.ChildReceipt(ctx, o.SessionID, o.TurnID, id)
	if err != nil {
		return "", err
	}
	if child.StartedAt.Before(declared) {
		return "", fmt.Errorf("execution predates objective")
	}
	obs := progress.VerificationObservation{ReceiptID: id, Objective: o, Selector: o.Predicate.Selector, Method: "child_exit", Observed: strconv.Itoa(child.Status), Executed: true}
	if o.Predicate.Kind == "suite" {
		obs.Method = "test_suite"
		single, scopeErr := t.SingleChild(ctx, o.SessionID, outcome.ProgramID)
		if scopeErr == nil && single == id && !outcome.Truncated && textfile.StringSHA256(source) == o.Predicate.Checker && goJSONChecker(source) {
			obs.Count, obs.Observed, obs.Skipped = goSuiteObservation(outcome.Stdout, o.Predicate.Selector)
		}
	}
	actual := o.Artifact
	actual.Version, actual.Identity = sourceledger.VerificationState(ctx, tc.Source.Observations, tools.HostWriteRoot(tc))
	return t.publishVerification(ctx, actual, obs)
}

func goSuiteObservation(output, selector string) (int, string, bool) {
	return objective.GoSuiteObservation(output, selector)
}

func goJSONChecker(source string) bool {
	return objective.GoJSONChecker(source)
}

func verificationHasReceipt(v *progress.VerificationRecord, receiptID string) bool {
	for _, attempt := range v.History {
		if attempt.Observation.ReceiptID == receiptID {
			return true
		}
	}
	return false
}
