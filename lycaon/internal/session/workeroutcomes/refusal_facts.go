package workeroutcomes

import (
	"slices"
	"strconv"

	"github.com/lycaon/lycaon/internal/progress"
)

const pendingLabelsShown = 3

// closeoutFacts names the fact that explains each reason an answer is held for.
var closeoutFacts = map[ReportEligibilityBlockReason]string{
	EligibilityBlockUnknownWorkerRead:       "closeout_workers_unread",
	EligibilityBlockUnknownProgressRead:     "closeout_plan_unread",
	EligibilityBlockUnknownCheckRead:        "closeout_checks_unread",
	EligibilityBlockPendingOverlays:         "closeout_changes_undecided",
	EligibilityBlockAskingDecisions:         "closeout_worker_asking",
	EligibilityBlockActionablePrerequisites: "closeout_prerequisite_failed",
	EligibilityBlockUnaccountedResults:      "closeout_result_unaccounted",
	EligibilityBlockPendingDeliveries:       "closeout_delivery_pending",
	EligibilityBlockActiveWorkers:           "closeout_workers_active",
	EligibilityBlockOpenProgress:            "closeout_plan_open",
	EligibilityBlockSourceVerification:      "closeout_check_unmet",
	EligibilityBlockSurfaceRequiresAction:   "closeout_action_required",
}

// EligibilityBlockReasons lists every reason an answer is held for.
func EligibilityBlockReasons() []ReportEligibilityBlockReason {
	out := make([]ReportEligibilityBlockReason, 0, len(closeoutFacts))
	for reason := range closeoutFacts {
		out = append(out, reason)
	}
	slices.Sort(out)
	return out
}

// RefusalFacts states why the answer is held, for the text that refuses it.
func (d ReportEligibilityDecision) RefusalFacts() map[string]any {
	facts := map[string]any{}
	if name, ok := closeoutFacts[d.BlockReason]; ok {
		facts[name] = true
	}
	if d.BlockReason != EligibilityBlockOpenProgress {
		return facts
	}
	facts["progress_open_items"] = d.PendingProgressCount
	facts["progress_has_one_open_item"] = d.PendingProgressCount == 1
	shown := make([]string, 0, pendingLabelsShown)
	for _, label := range d.PendingLabels {
		if len(shown) == pendingLabelsShown {
			break
		}
		shown = append(shown, strconv.Quote(progress.PreviewLabel(label)))
	}
	if len(shown) > 0 {
		facts["progress_open_labels"] = shown
		facts["progress_open_omitted"] = len(d.PendingLabels) - len(shown)
	}
	if d.FailedChecks > 0 {
		facts["progress_failed_checks"] = d.FailedChecks
	}
	return facts
}

func pendingLabels(snap progress.Snapshot) []string {
	var out []string
	for _, row := range snap.Rows {
		if row.State == progress.ProgressStatePending {
			out = append(out, row.Label)
		}
	}
	return out
}

func failedChecks(pendingIDs []string, failed map[string]struct{}) int {
	n := 0
	for _, id := range pendingIDs {
		if _, ok := failed[id]; ok {
			n++
		}
	}
	return n
}
