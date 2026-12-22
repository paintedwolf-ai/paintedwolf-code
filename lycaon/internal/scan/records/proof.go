package records

import scanbase "github.com/lycaon/lycaon/internal/scan"

// RequiredRoot identifies one root frozen into a scan pass at start time.
type RequiredRoot = scanbase.RequiredRoot

// PassRecord is the durable host record of one scan pass.
type PassRecord = scanbase.PassRecord

// Proof binds one root's host-computed scan answer to its operation, result
// digest, scope, audience, pass, baseline, and inventory revision.
type Proof = scanbase.PassProof

// GateExpectation specifies what a project-wide workflow gate requires.
type GateExpectation = scanbase.GateExpectation

// GateProofError describes why a set of per-root proofs failed gate verification.
type GateProofError = scanbase.GateProofError

// ComputeResultDigest hashes the canonical host-computed rows for an operation.
func ComputeResultDigest(operation string, canonicalRows ...string) string {
	return scanbase.ComputeResultDigest(operation, canonicalRows...)
}

// ComputeProofDigest hashes the canonical proof fields.
func ComputeProofDigest(p Proof) string {
	return scanbase.ComputeProofDigest(p)
}

// VerifyProjectWideGate verifies per-root proofs against a frozen pass record.
func VerifyProjectWideGate(pass PassRecord, proofs []Proof, expected GateExpectation) error {
	return scanbase.VerifyProjectWideGate(pass, proofs, expected)
}

// ScanAccountingNotInWorkflowCode is emitted when scan_accounting() is queried
// outside an active workflow run.
const ScanAccountingNotInWorkflowCode = "SCAN_ACCOUNTING_NOT_IN_WORKFLOW"

// AccountingNotInWorkflowError is a typed coded error for scan_accounting()
// outside an active workflow run.
type AccountingNotInWorkflowError struct{}

func (e *AccountingNotInWorkflowError) Error() string { return ScanAccountingNotInWorkflowCode }
func (e *AccountingNotInWorkflowError) RejectCode() string {
	return ScanAccountingNotInWorkflowCode
}
func (e *AccountingNotInWorkflowError) RejectData() map[string]any {
	return map[string]any{"reason": "no_active_workflow_run"}
}

// ErrScanAccountingNotInWorkflow is returned when scan_accounting() is
// queried outside an active workflow run.
var ErrScanAccountingNotInWorkflow error = &AccountingNotInWorkflowError{}
