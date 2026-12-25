package native

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"

	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/objective"
	"github.com/lycaon/lycaon/pkg/api"
)

// runObjectiveChecker runs the checker through the program runtime, whose settlement records the
// verification. It returns the settled record only when this program's own matching child
// receipt was recorded; otherwise it returns the program outcome.
func (t *VerifyTool) runObjectiveChecker(ctx context.Context, tc tools.ToolContext, resolved objective.ResolvedObjective, args map[string]any, source string) (string, error) {
	o := resolved.Objective
	if o.Artifact.Kind != progress.VerificationArtifactSourceTree || t.Programs == nil || t.MatchingChild == nil || tc.Effects.Out == nil {
		return "", fmt.Errorf("verification requires the declared source tree and checker")
	}
	program := maps.Clone(args)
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
	// A parked program has not produced a terminal check.
	if run == nil {
		return raw, nil
	}
	if run.Verdict == api.SourceVerdictUnverifiable || run.SourceRevision != o.Artifact.Version || run.SourceRootDigest != o.Artifact.Identity || !run.IsCheck || run.UserIntentID != o.TurnID {
		return raw, nil
	}
	var outcome command.ProgramOutcome
	if err := json.Unmarshal([]byte(raw), &outcome); err != nil {
		return "", err
	}
	if outcome.ProgramID != run.ProgramID || outcome.ProgramID == "" {
		return raw, nil
	}
	// A failed receipt or progress lookup leaves the program outcome as the result.
	childID, matchErr := t.MatchingChild(ctx, o.SessionID, outcome.ProgramID, source, o.Predicate.Checker)
	if matchErr == nil && childID != "" {
		if plans, ok := t.Progress.(interface {
			Plan(context.Context, string) (progress.Snapshot, []progress.Check, error)
		}); ok {
			if _, checks, planErr := plans.Plan(ctx, o.SessionID); planErr == nil {
				for _, check := range checks {
					if check.Record != nil && check.Record.CheckID == resolved.CheckID && verificationHasReceipt(check.Record, childID) {
						return marshalVerificationResult(check)
					}
				}
			}
		} else if snap, snapErr := t.Progress.Snapshot(ctx, o.SessionID); snapErr == nil {
			for _, row := range snap.Rows {
				if row.ID == o.ItemID && row.Verification != nil && row.Verification.CheckID == resolved.CheckID && verificationHasReceipt(row.Verification, childID) {
					return marshalVerificationResult(progress.Check{ItemID: row.ID, Record: row.Verification})
				}
			}
		}
	}
	return raw, nil
}

func verificationHasReceipt(v *progress.VerificationRecord, receiptID string) bool {
	for _, attempt := range v.History {
		if attempt.Observation.ReceiptID == receiptID {
			return true
		}
	}
	return false
}
