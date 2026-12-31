package workercompletion_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/verification"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestVerificationFailureDoesNotDowngradeDeliveredWork(t *testing.T) {
	proof := workercompletion.WorkerCompletionProof{
		ChangedPaths: []string{"material"}, Changed: &api.ChangedPathSummary{Files: 1, Sample: []string{"material"}}, SourceRevision: "content", SourceRootDigest: "root",
		Verification: &verification.Assessment{Method: verification.Blocked, Reason: "Required service is unavailable."},
	}
	report := workercompletion.EnrichWorkerCompletionReport(workercompletion.WorkerCompletionReport{LegStatus: "complete"}, proof, "complete")
	if report.LegStatus != "complete" || report.SuggestedNextTask != "" {
		t.Fatalf("report forced more work: %+v", report)
	}
	if len(report.EvidenceObligations) != 1 || report.EvidenceObligations[0].Status != "unmet" {
		t.Fatalf("validation limitation disappeared: %+v", report)
	}
}

func TestVerificationTerminalJoinReplacesLaunchWithoutDuplication(t *testing.T) {
	proof := workercompletion.WorkerCompletionProof{InvocationReceipts: []workercompletion.WorkerInvocationReceipt{
		{ID: "launch", CheckID: "call", Tool: "command", IsCheck: true, Status: api.InvocationStatusCompleted},
	}}
	terminal := workercompletion.WorkerInvocationReceipt{ID: "terminal", CheckID: "call", Tool: "command", IsCheck: true, Status: api.InvocationStatusCompleted, Verdict: "passed", SourceRevision: "launch-content"}
	proof = proof.WithSourceRuns([]workercompletion.WorkerInvocationReceipt{terminal, terminal})
	if len(proof.InvocationReceipts) != 1 || proof.InvocationReceipts[0].Verdict != "passed" || proof.InvocationReceipts[0].SourceRevision != "launch-content" {
		t.Fatalf("terminal projection=%+v", proof.InvocationReceipts)
	}
}

func TestVerificationLatestFailureRemainsVisible(t *testing.T) {
	proof := workercompletion.WorkerCompletionProof{ChangedPaths: []string{"material"}, Changed: &api.ChangedPathSummary{Files: 1, Sample: []string{"material"}}, SourceRevision: "content", SourceRootDigest: "root",
		InvocationReceipts: []workercompletion.WorkerInvocationReceipt{
			{ID: "old", Tool: "command", IsCheck: true, Command: "check  all", Status: api.InvocationStatusCompleted, Verdict: "passed", SourceRevision: "content", SourceRootDigest: "root"},
			{ID: "latest", Tool: "command", IsCheck: true, Command: "check all", Status: api.InvocationStatusCompleted, Verdict: "failed", SourceRevision: "content", SourceRootDigest: "root"},
		},
	}
	status, _, _ := workercompletion.SourceEvidenceView(proof)
	if status != workercompletion.EvidenceStatusUnmet {
		t.Fatalf("old pass hid latest failure: %s", status)
	}
}

func TestVerificationOrdinaryCommandIsNotCheckEvidence(t *testing.T) {
	declared := ""
	proof := workercompletion.WorkerCompletionProof{DeclaredCommand: &declared, ChangedPaths: []string{"material"}, Changed: &api.ChangedPathSummary{Files: 1, Sample: []string{"material"}}, SourceRevision: "content", SourceRootDigest: "root",
		InvocationReceipts: []workercompletion.WorkerInvocationReceipt{{ID: "ordinary", Tool: "command", Command: "inspect-state", Status: api.InvocationStatusCompleted, Verdict: "passed", SourceRevision: "content", SourceRootDigest: "root"}},
	}
	status, _, _ := workercompletion.SourceEvidenceView(proof)
	if status != workercompletion.EvidenceStatusUnmet {
		t.Fatal("ordinary command fabricated test evidence")
	}
	proof.InvocationReceipts[0].IsCheck = true
	status, _, _ = workercompletion.SourceEvidenceView(proof)
	if status != workercompletion.EvidenceStatusSatisfied {
		t.Fatal("nominated check did not count")
	}
}

func TestWorkerCheckOrderAcrossTranscriptAndLedger(t *testing.T) {
	check := func(id, command, verdict string) workercompletion.WorkerInvocationReceipt {
		r := workercompletion.WorkerInvocationReceipt{
			ID: id, CheckID: id, WorkerJobID: "job", Tool: "command", IsCheck: true, Command: command, Cwd: ".",
			Status: api.InvocationStatusCompleted, Verdict: verdict,
		}
		if verdict == api.SourceVerdictPassed {
			r.SourceRevision, r.SourceRootDigest = "rev", "root"
		}
		return r
	}
	pass := check("one", "check", api.SourceVerdictPassed)
	mixed := check("two", "check", api.SourceVerdictUnverifiable)
	launch := check("one", "check", "")
	other := check("two", "other", api.SourceVerdictUnverifiable)
	type attempts []workercompletion.WorkerInvocationReceipt
	for _, tc := range []struct {
		name       string
		transcript attempts
		ledger     attempts
		want       string
	}{
		{"paired launch", attempts{launch}, attempts{pass}, workercompletion.EvidenceStatusSatisfied},
		{"distinct commands", attempts{other}, attempts{pass}, workercompletion.EvidenceStatusSatisfied},
		{"independent attempts", attempts{mixed}, attempts{pass}, workercompletion.EvidenceStatusUnmet},
		{"later transcript", attempts{pass, mixed}, attempts{pass}, workercompletion.EvidenceStatusUnmet},
		{"later ledger", attempts{mixed}, attempts{mixed, pass}, workercompletion.EvidenceStatusSatisfied},
		{"transcript retry", attempts{mixed, pass}, attempts{mixed}, workercompletion.EvidenceStatusSatisfied},
		{"distinct receipt and call id retry", attempts{
			{ID: "rec-1", CheckID: "chk-1", WorkerJobID: "job", Tool: "command", IsCheck: true, Command: "check", Cwd: ".", Status: api.InvocationStatusCompleted, Verdict: api.SourceVerdictUnverifiable},
			{ID: "one", CheckID: "chk-2", WorkerJobID: "job", Tool: "command", IsCheck: true, Command: "check", Cwd: ".", Status: api.InvocationStatusCompleted, Verdict: api.SourceVerdictPassed, SourceRevision: "rev", SourceRootDigest: "root"},
		}, attempts{
			{ID: "rec-1", CheckID: "chk-1", WorkerJobID: "job", Tool: "command", IsCheck: true, Command: "check", Cwd: ".", Status: api.InvocationStatusCompleted, Verdict: api.SourceVerdictUnverifiable},
		}, workercompletion.EvidenceStatusSatisfied},
		{"disagreeing order", attempts{pass, mixed}, attempts{mixed, pass}, workercompletion.EvidenceStatusUnmet},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proof := workercompletion.WorkerCompletionProof{
				Changed: &api.ChangedPathSummary{Files: 1}, InvocationReceipts: tc.transcript,
				SourceRevision: "rev", SourceRootDigest: "root",
			}
			joined := proof.WithJobSourceRuns("job", nil, tc.ledger)
			status, _, refs := workercompletion.SourceEvidenceView(joined)
			if status != tc.want || (status == workercompletion.EvidenceStatusSatisfied && (len(refs) != 1 || refs[0] != "one")) {
				t.Fatalf("got %s with refs %v, want %s", status, refs, tc.want)
			}
		})
	}
}
