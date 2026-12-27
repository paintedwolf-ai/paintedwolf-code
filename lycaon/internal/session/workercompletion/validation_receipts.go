package workercompletion

import (
	"maps"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/verification"
	"github.com/lycaon/lycaon/pkg/api"
)

func (proof WorkerCompletionProof) matchesProject(r WorkerInvocationReceipt) bool {
	if proof.DeclaredCommand == nil || strings.TrimSpace(*proof.DeclaredCommand) == "" {
		return false
	}
	return r.Cwd == "." && commandsurface.SameCommandLine(r.Command, *proof.DeclaredCommand)
}

// Pin the job's checks before choosing which obligation each one answers.
func (proof WorkerCompletionProof) recordedCheck(r WorkerInvocationReceipt) bool {
	if r.Status != api.InvocationStatusCompleted {
		return false
	}
	if r.Tool == toolcontract.ToolCompleteLeg {
		return proof.Verification.Valid() && proof.Verification.Method == verification.Inspection
	}
	return r.Verdict != "" && toolcontract.IsClass(r.Tool, toolcontract.ClassProgramExecution) &&
		(r.IsCheck || r.Tool == toolcontract.ToolVerify || proof.matchesProject(r))
}

func (proof WorkerCompletionProof) supportsValidation(r WorkerInvocationReceipt) bool {
	if proof.Verification.Valid() {
		switch proof.Verification.Method {
		case verification.Inspection:
			return r.Tool == toolcontract.ToolCompleteLeg
		case verification.Targeted:
			return r.IsCheck
		}
	}
	if proof.DeclaredCommand == nil {
		return r.Tool == toolcontract.ToolVerify
	}
	return strings.TrimSpace(*proof.DeclaredCommand) == "" || proof.matchesProject(r)
}

// Select the last terminal attempt before comparing identities. A retry
// without a stable revision cannot leave its predecessor current.
func (proof WorkerCompletionProof) indexChecks(receipts []WorkerInvocationReceipt) (latest map[string]int, byCall map[string]string) {
	latest = make(map[string]int)
	byCall = make(map[string]string)
	for i, r := range receipts {
		if proof.recordedCheck(r) {
			key := commandsurface.CheckKey(r.Command, r.Cwd)
			latest[key] = i
			if r.CheckID != "" {
				byCall[r.CheckID] = key
			}
		}
	}
	return latest, byCall
}

// CurrentChecks returns the latest command checks of this exact source.
// Each plan criterion names its own command independently of project validation.
func (proof WorkerCompletionProof) CurrentChecks() []WorkerInvocationReceipt {
	return proof.currentReceipts(func(r WorkerInvocationReceipt) bool {
		return r.Tool != toolcontract.ToolCompleteLeg
	})
}

func (proof WorkerCompletionProof) currentReceipts(accept func(WorkerInvocationReceipt) bool) []WorkerInvocationReceipt {
	if proof.SourceRevision == "" || proof.SourceRootDigest == "" {
		return nil
	}
	latest, _ := proof.indexChecks(proof.InvocationReceipts)
	var current []WorkerInvocationReceipt
	for _, i := range slices.Sorted(maps.Values(latest)) {
		r := proof.InvocationReceipts[i]
		if r.SourceRevision == proof.SourceRevision && r.SourceRootDigest == proof.SourceRootDigest && accept(r) {
			current = append(current, r)
		}
	}
	return current
}

// WithObservationFreshness verifies the current result of each selected check.
// A stale result still supersedes prior attempts. Keep all retained receipts intact.
func (proof WorkerCompletionProof) WithObservationFreshness(fresh func(string) bool) WorkerCompletionProof {
	for _, receipt := range proof.currentReceipts(proof.supportsValidation) {
		if receipt.Verdict == api.SourceVerdictPassed &&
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
		foreign := run.WorkerJobID != "" && run.WorkerJobID != jobID
		if foreign && !calls[run.CheckID] {
			continue
		}
		if foreign || seen[run.CheckID] {
			proof.Verification = &verification.Assessment{Method: verification.Blocked, Reason: noCurrentValidation}
			return proof
		}
		seen[run.CheckID] = true
		owned = append(owned, run)
	}
	if len(owned) == 0 || len(proof.InvocationReceipts) == 0 {
		return proof.WithSourceRuns(owned)
	}
	return proof.joinTerminalChecks(owned)
}

// A common terminal result can order a retry across the transcript and
// ledger. Launch-only rows say nothing about when the command finished.
func (proof WorkerCompletionProof) joinTerminalChecks(runs []WorkerInvocationReceipt) WorkerCompletionProof {
	transcript, inTranscript := proof.indexChecks(proof.InvocationReceipts)
	ledger, inLedger := proof.indexChecks(runs)
	later := make(map[string]bool)
	for key, index := range ledger {
		i, ok := transcript[key]
		if !ok {
			continue
		}
		a, b := proof.InvocationReceipts[i], runs[index]
		if a.CheckID == b.CheckID {
			continue
		}
		// If neither source orders the attempts, or they disagree, the
		// latest outcome cannot be established.
		ledgerOrders := inLedger[a.CheckID] == key
		transcriptOrders := inTranscript[b.CheckID] == key
		if ledgerOrders == transcriptOrders {
			proof.Verification = &verification.Assessment{Method: verification.Blocked, Reason: noCurrentValidation}
			return proof
		}
		if transcriptOrders {
			later[a.ID] = true
		}
	}
	joined := proof.WithSourceRuns(runs)
	if len(later) > 0 {
		// WithSourceRuns normally places the terminal ledger last.
		var retries []WorkerInvocationReceipt
		joined.InvocationReceipts = slices.DeleteFunc(joined.InvocationReceipts, func(r WorkerInvocationReceipt) bool {
			if later[r.ID] {
				retries = append(retries, r)
				return true
			}
			return false
		})
		joined.InvocationReceipts = append(joined.InvocationReceipts, retries...)
	}
	return joined
}

// CheckIDs pins every eligible attempt. Only a check with a complete
// identity gives the caller a reason to survey the workspace.
func (proof WorkerCompletionProof) CheckIDs() (ids []string, canCompare bool) {
	if proof.Verification.Valid() && proof.Verification.Method == verification.Blocked {
		return nil, false
	}
	for _, r := range proof.InvocationReceipts {
		if !proof.recordedCheck(r) {
			continue
		}
		if r.ID == "" {
			return nil, false
		}
		ids = append(ids, r.ID)
		if r.SourceRevision != "" && r.SourceRootDigest != "" {
			canCompare = true
		}
	}
	return ids, canCompare
}

// WithSettledChecks requires the same checks in the same order. A later
// result may supersede an earlier one even when their revisions match.
func (proof WorkerCompletionProof) WithSettledChecks(report *api.WorkerChangeReport) WorkerCompletionProof {
	proof.SourceRevision, proof.SourceRootDigest = "", ""
	if report == nil || report.SourceRevision == "" || report.SourceRootDigest == "" {
		return proof
	}
	if ids, canCompare := proof.CheckIDs(); canCompare && slices.Equal(report.SettledCheckIds, ids) {
		proof.SourceRevision, proof.SourceRootDigest = report.SourceRevision, report.SourceRootDigest
	}
	return proof
}
