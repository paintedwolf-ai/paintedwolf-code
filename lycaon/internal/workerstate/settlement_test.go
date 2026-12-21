package workerstate_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/workerstate"
)

// Invariants I1 and I18: exhaustive check of the settlement decision table over
// endings, result provenances, leg statuses, outstanding counts, stop/closed/
// recovering flags, sealing, and policy refusals.
func TestDecideSettlementTable(t *testing.T) {
	provenances := []string{
		"",
		"complete_leg",
		"cancel_complete_leg",
		"stopped",
		"report_missing",
		"spend_limit",
		"decision_pending",
	}
	legStatuses := []string{"", "complete", "partial", "blocked"}
	refusals := append([]workerstate.NextRefusal{workerstate.RefusalNone}, workerstate.AllNextRefusals...)

	for _, jobCanceled := range []bool{false, true} {
		for _, jobFailed := range []bool{false, true} {
			for _, asking := range []bool{false, true} {
				for _, stopRequested := range []bool{false, true} {
					for _, prov := range provenances {
						for _, leg := range legStatuses {
							for _, outstanding := range []int{0, 1} {
								for _, closed := range []bool{false, true} {
									for _, recovering := range []bool{false, true} {
										for _, changed := range []bool{false, true} {
											for _, sealed := range []bool{false, true} {
												for _, ref := range refusals {
													for _, ahead := range []int{0, 2} {
														for _, unhandled := range []int{0, 1, 2, 3} {
															f := workerstate.SettlementFacts{
																JobCanceled:             jobCanceled,
																JobFailed:               jobFailed,
																Asking:                  asking,
																StopRequested:           stopRequested,
																Provenance:              prov,
																LegStatus:               leg,
																OutstandingInstructions: outstanding,
																WorkerClosed:            closed,
																WorkerRecovering:        recovering,
																ChangedFiles:            changed,
																ResultSealed:            sealed,
																Refusal:                 ref,
																ResultsAhead:            ahead,
																UnhandledResults:        unhandled,
															}
															got := workerstate.DecideSettlement(f)
															want := expectedSettlement(f)
															if got != want {
																t.Fatalf("DecideSettlement(%+v) = %+v, want %+v", f, got, want)
															}
														}
													}
												}
											}
										}
									}
								}
							}
						}
					}
				}
			}
		}
	}
}

func expectedSettlement(f workerstate.SettlementFacts) workerstate.SettlementDecision {
	if f.Asking || f.JobCanceled || f.JobFailed || f.StopRequested || f.Provenance != workerstate.ResultProvenanceCompleteLeg {
		return workerstate.SettlementDecision{}
	}
	var startedBy string
	if f.LegStatus == "partial" {
		startedBy = workerstate.SettlementStartedByContinuation
	} else if (f.LegStatus == "complete" || f.LegStatus == "blocked") && f.OutstandingInstructions > 0 {
		startedBy = workerstate.SettlementStartedByInstruction
	}
	if startedBy == "" || f.WorkerClosed || f.WorkerRecovering {
		return workerstate.SettlementDecision{}
	}
	if f.ChangedFiles && !f.ResultSealed {
		return workerstate.SettlementDecision{Refused: workerstate.RefusalResultUnsealed}
	}
	if f.Refusal != workerstate.RefusalNone {
		return workerstate.SettlementDecision{Refused: f.Refusal}
	}
	if f.OutstandingInstructions == 0 && f.UnhandledResults > f.ResultsAhead {
		return workerstate.SettlementDecision{Refused: workerstate.RefusalResultsWaiting}
	}
	return workerstate.SettlementDecision{AdmitNext: true, StartedBy: startedBy}
}
