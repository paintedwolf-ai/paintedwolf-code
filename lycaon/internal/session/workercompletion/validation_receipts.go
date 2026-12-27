package workercompletion

import (
	"slices"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/verification"
	"github.com/lycaon/lycaon/pkg/api"
)

// currentValidationReceipts selects the last settled result of each current check.
func currentValidationReceipts(proof WorkerCompletionProof) []WorkerInvocationReceipt {
	var out []WorkerInvocationReceipt
	indices := make(map[string]int)
	for _, receipt := range proof.InvocationReceipts {
		if receipt.SourceRevision != proof.SourceRevision || receipt.SourceRootDigest != proof.SourceRootDigest {
			continue
		}
		if proof.Verification.Valid() && proof.Verification.Method == verification.Inspection {
			if receipt.Tool == toolcontract.ToolCompleteLeg {
				out = append(out, receipt)
			}
			continue
		}
		if !sourceRunReceipt(receipt) || receipt.Verdict == "" {
			continue
		}
		key := commandsurface.CheckKey(receipt.Command, receipt.Cwd)
		if i, ok := indices[key]; ok {
			out[i] = receipt
		} else {
			indices[key] = len(out)
			out = append(out, receipt)
		}
	}
	return out
}

// WithObservationFreshness verifies the current result of each selected check.
// A stale result still supersedes prior attempts. Keep all retained receipts intact.
func (proof WorkerCompletionProof) WithObservationFreshness(fresh func(string) bool) WorkerCompletionProof {
	for _, receipt := range currentValidationReceipts(proof) {
		if receipt.Verdict == api.SourceVerdictPassed && validationReceipt(receipt, proof) &&
			(receipt.CheckID == "" || !fresh(receipt.CheckID)) {
			proof.Verification = &verification.Assessment{
				Method: verification.Blocked,
				Reason: "The check's workspace observations are stale or unavailable.",
			}
			break
		}
	}
	return proof
}

// WithJobSourceRuns honors the job that recorded each terminal result. For
// detached results without a job, the launch must belong to this job.
func (proof WorkerCompletionProof) WithJobSourceRuns(jobID string, messages []api.Message, runs []WorkerInvocationReceipt) WorkerCompletionProof {
	if len(runs) == 0 {
		return proof
	}
	calls := make(map[string]bool)
	for _, msg := range messages {
		for _, call := range msg.ToolCalls {
			calls[call.ID] = true
		}
		if result := msg.ToolResult; result != nil {
			calls[result.ToolCallID] = true
			if result.Invocation != nil {
				calls[result.Invocation.ToolCallID] = true
			}
		}
	}
	var owned []WorkerInvocationReceipt
	seen := make(map[string]bool)
	for _, run := range runs {
		if run.CheckID == "" || (run.WorkerJobID == "" && !calls[run.CheckID]) {
			continue
		}
		if run.WorkerJobID != "" && run.WorkerJobID != jobID {
			if calls[run.CheckID] {
				proof.Verification = &verification.Assessment{Method: verification.Blocked, Reason: "The check belongs to a different worker job."}
				return proof
			}
			continue
		}
		if seen[run.CheckID] {
			proof.Verification = &verification.Assessment{Method: verification.Blocked, Reason: "The check has multiple terminal results."}
			return proof
		}
		seen[run.CheckID] = true
		owned = append(owned, run)
	}
	return proof.WithSourceRuns(owned)
}

// CheckIDs identifies the receipts that can be compared to a settled version.
func (proof WorkerCompletionProof) CheckIDs() []string {
	if proof.Verification.Valid() && proof.Verification.Method == verification.Blocked {
		return nil
	}
	var ids []string
	for _, r := range proof.InvocationReceipts {
		if r.ID != "" && r.SourceRevision != "" && r.SourceRootDigest != "" && validationReceipt(r, proof) {
			ids = append(ids, r.ID)
		}
	}
	return ids
}

// WithSettledChecks requires the same checks in the same order. A later
// result may supersede an earlier one even when their revisions match.
func (proof WorkerCompletionProof) WithSettledChecks(report *api.WorkerChangeReport) WorkerCompletionProof {
	proof.SourceRevision, proof.SourceRootDigest = "", ""
	if report != nil && report.SourceRevision != "" && report.SourceRootDigest != "" &&
		len(report.SettledCheckIds) > 0 && slices.Equal(report.SettledCheckIds, proof.CheckIDs()) {
		proof.SourceRevision, proof.SourceRootDigest = report.SourceRevision, report.SourceRootDigest
	}
	return proof
}
