package workercompletion

import (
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
